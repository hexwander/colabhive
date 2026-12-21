// Popup UI for the ColabHive Browser Connector (multi-account local one-click connect).
"use strict";

const els = {
  badge: document.getElementById("status-badge"),
  statusDetail: document.getElementById("status-detail"),
  sessionsWrap: document.getElementById("sessions-wrap"),
  sessionsList: document.getElementById("sessions-list"),
  singleTabRow: document.getElementById("single-tab-row"),
  tabDetail: document.getElementById("tab-detail"),
  tabWarning: document.getElementById("tab-warning"),
  error: document.getElementById("error-text"),
  serverUrl: document.getElementById("server-url"),
  localStatus: document.getElementById("local-status"),
  localAccountField: document.getElementById("local-account-field"),
  localAccount: document.getElementById("local-account"),
  localConnect: document.getElementById("local-connect-btn"),
  localHint: document.getElementById("local-hint"),
  disconnect: document.getElementById("disconnect-btn"),
};

const DEFAULT_LOCAL_SERVER = "http://127.0.0.1:7860";

let serverInputInitialized = false;
let pollTimer = null;
let localPollTimer = null;
let serverInputDebounce = null;
let lastBridge = {};
let lastSessions = [];
let localInfo = null;
let localPref = null;
let localBusy = false;
let localDiscoverBusy = false;
let localDiscoverSeq = 0;
let lastAccountSignature = "";
let lastSessionsSignature = "";
let localActionError = "";

els.serverUrl.value = DEFAULT_LOCAL_SERVER;

function setBadge(kind, text) {
  els.badge.className = "badge badge-" + kind;
  els.badge.textContent = text;
  document.body.dataset.state = kind;
}

function setActionError(msg) {
  localActionError = msg || "";
  renderError();
}

function renderError() {
  const err = localActionError || (lastBridge && lastBridge.error);
  if (err) {
    els.error.textContent = err;
    els.error.hidden = false;
  } else {
    els.error.textContent = "";
    els.error.hidden = true;
  }
}

function connectedIdSet() {
  const set = new Set();
  for (const s of lastSessions) {
    if (s && s.connected && s.accountId) set.add(s.accountId);
  }
  return set;
}

function connectingIdSet() {
  const set = new Set();
  for (const s of lastSessions) {
    if (s && !s.connected && s.status === "connecting" && s.accountId) set.add(s.accountId);
  }
  return set;
}

function pickPreferredAccountId(accounts) {
  if (!Array.isArray(accounts) || accounts.length === 0) return "";
  const connSet = connectedIdSet();
  const usable = (a) =>
    a.enabled !== false &&
    a.health !== "AUTH_EXPIRED" &&
    a.health !== "REVOKED_BY_USER";
  // When some accounts are already connected, suggest the next unconnected healthy account!
  const nextUnconnectedIdle = accounts.find(
    (a) => !connSet.has(a.id) && !a.browser_connected && usable(a) && Number(a.active_assignments || 0) === 0,
  );
  if (nextUnconnectedIdle) return nextUnconnectedIdle.id;
  const nextUnconnected = accounts.find((a) => !connSet.has(a.id) && !a.browser_connected && usable(a));
  if (nextUnconnected) return nextUnconnected.id;
  if (localPref && localPref.accountId && accounts.some((a) => a.id === localPref.accountId)) {
    return localPref.accountId;
  }
  return accounts[0].id;
}

function accountOptionLabel(a, isConn) {
  const parts = [a.email || a.id];
  if (a.subscription_tier) parts.push(a.subscription_tier);
  if (isConn || a.browser_connected) parts.push("✓ 已连接");
  if (a.enabled === false) parts.push("paused");
  return parts.join(" · ");
}

function shortTabTag(tab) {
  if (!tab || !tab.url) return "等待打开 Colab 标签页…";
  try {
    const u = new URL(tab.url);
    const au = u.searchParams.get("authuser");
    return au !== null ? `Colab tab · authuser=${au}` : "Colab tab";
  } catch {
    return tab.url;
  }
}

function renderSessionsList() {
  const sig = JSON.stringify(
    lastSessions.map((s) => [s.accountId, s.accountEmail, s.connected, s.status, s.error, s.tab && s.tab.url]),
  );
  if (sig === lastSessionsSignature) return;
  lastSessionsSignature = sig;

  if (!Array.isArray(lastSessions) || lastSessions.length === 0) {
    els.sessionsWrap.hidden = true;
    els.sessionsList.innerHTML = "";
    els.singleTabRow.hidden = false;
    return;
  }

  els.sessionsWrap.hidden = false;
  els.singleTabRow.hidden = true;
  els.sessionsList.innerHTML = "";

  for (const s of lastSessions) {
    const li = document.createElement("li");
    li.className = "session-item";

    const meta = document.createElement("div");
    meta.className = "session-meta";

    const title = document.createElement("div");
    title.className = "session-title";

    const dot = document.createElement("span");
    dot.className =
      "session-dot " +
      (s.connected ? "is-connected" : s.status === "connecting" ? "is-connecting" : s.status === "error" ? "is-error" : "");

    const email = document.createElement("span");
    email.className = "session-email";
    email.textContent = s.accountEmail || s.accountId;
    email.title = s.accountEmail || s.accountId;

    title.appendChild(dot);
    title.appendChild(email);

    const sub = document.createElement("span");
    if (s.status === "error" && s.error) {
      sub.className = "session-sub is-error";
      sub.textContent = s.error;
    } else if (s.status === "connecting") {
      sub.className = "session-sub";
      sub.textContent = "正在连接握手…";
    } else {
      sub.className = "session-sub";
      sub.textContent = shortTabTag(s.tab);
      if (s.tab && s.tab.url) sub.title = s.tab.url;
    }

    meta.appendChild(title);
    meta.appendChild(sub);

    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "session-disconnect";
    btn.textContent = s.connected ? "断开" : "移除";
    btn.addEventListener("click", async () => {
      btn.disabled = true;
      try {
        await chrome.runtime.sendMessage({ type: "disconnect", accountId: s.accountId });
        setActionError("");
        await refresh();
        void refreshLocal();
      } catch {}
    });

    li.appendChild(meta);
    li.appendChild(btn);
    els.sessionsList.appendChild(li);
  }
}

function updateLocalControls() {
  const connSet = connectedIdSet();
  const ingSet = connectingIdSet();
  const connectedCount = connSet.size;
  const accounts = localInfo && localInfo.ok && Array.isArray(localInfo.accounts) ? localInfo.accounts : [];

  if (!localInfo) {
    els.localStatus.textContent = "Checking…";
  } else if (localInfo.ok) {
    els.localStatus.textContent =
      accounts.length > 0 ? `Found ${accounts.length} account(s)` : "No Colab account";
  } else {
    els.localStatus.textContent = "Not detected";
  }

  const showAccounts = Boolean(localInfo && localInfo.ok && accounts.length > 0);
  els.localAccountField.hidden = !showAccounts;
  if (showAccounts) {
    const sig = JSON.stringify(
      accounts.map((a) => [
        a.id,
        a.email,
        a.enabled,
        a.health,
        a.subscription_tier,
        a.active_assignments,
        a.browser_connected,
        connSet.has(a.id),
      ]),
    );
    if (sig !== lastAccountSignature) {
      const previous = els.localAccount.value;
      lastAccountSignature = sig;
      els.localAccount.innerHTML = "";
      for (const a of accounts) {
        const opt = document.createElement("option");
        opt.value = a.id;
        opt.dataset.email = a.email || "";
        opt.textContent = accountOptionLabel(a, connSet.has(a.id));
        els.localAccount.appendChild(opt);
      }
      const prevStillValid = accounts.some((a) => a.id === previous);
      const nextValue = prevStillValid ? previous : pickPreferredAccountId(accounts);
      if (nextValue) els.localAccount.value = nextValue;
    }
    els.localAccount.disabled = localBusy;
  } else {
    lastAccountSignature = "";
    els.localAccount.disabled = false;
  }

  const selectedId = els.localAccount.value || "";
  const selectedConnected = Boolean(selectedId && connSet.has(selectedId));
  const selectedConnecting = Boolean(selectedId && ingSet.has(selectedId));

  if (localBusy || selectedConnecting) {
    els.localConnect.disabled = true;
    els.localConnect.textContent = "连接中… / Connecting…";
    els.localConnect.dataset.mode = "busy";
  } else if (selectedConnected) {
    els.localConnect.disabled = true;
    els.localConnect.textContent = "该账号已连接 / Connected";
    els.localConnect.dataset.mode = "connected";
  } else {
    els.localConnect.disabled = !showAccounts;
    els.localConnect.textContent =
      connectedCount > 0 ? "再连一个账号 / Add account" : "一键连接（无需配对码）";
    els.localConnect.dataset.mode = "idle";
  }

  els.disconnect.hidden = lastSessions.length === 0;
  els.disconnect.textContent = lastSessions.length > 1 ? "全部断开" : "Disconnect";

  if (localInfo && localInfo.ok) {
    if (accounts.length === 0) {
      els.localHint.textContent =
        "已连接本地 ColabHive，但还没有 Google Colab 账号。请先在 ColabHive 添加账号，再回来连接。";
    } else {
      els.localHint.textContent =
        "支持单浏览器同时连多个 Google 账号并行抢卡：选择下一个账号点上方按钮，扩展会在后台为它打开独立 Colab 标签页并自动匹配 authuser。";
    }
  } else {
    els.localHint.textContent =
      "未检测到本地 ColabHive（默认 http://127.0.0.1:7860）。请先启动 ColabHive 桌面端。";
  }
}

function render(state) {
  if (!state) return;
  const bridge = state.bridge || {};
  lastBridge = bridge;
  lastSessions = Array.isArray(state.sessions) ? state.sessions : [];
  const config = state.config || null;
  localPref = state.localPref || localPref;

  if (!serverInputInitialized) {
    els.serverUrl.value =
      (config && config.serverUrl) ||
      (state.localPref && state.localPref.serverUrl) ||
      DEFAULT_LOCAL_SERVER;
    serverInputInitialized = true;
    void refreshLocal();
  }

  const connCount = Number(bridge.connectedCount || 0);
  if (connCount > 0) {
    setBadge("connected", connCount > 1 ? `${connCount} Connected` : "Connected");
    els.statusDetail.textContent =
      connCount > 1
        ? `${connCount} 个浏览器账号并行在线`
        : bridge.accountEmail
          ? "Connected as " + bridge.accountEmail
          : "Connected";
  } else if (bridge.status === "connecting") {
    setBadge("connecting", "Connecting");
    els.statusDetail.textContent = "Waiting for ColabHive handshake…";
  } else if (bridge.status === "error") {
    setBadge("error", "Error");
    els.statusDetail.textContent = "Connection failed";
  } else {
    setBadge("disconnected", "Disconnected");
    els.statusDetail.textContent = "Not connected";
  }

  const tab = state.activeTab;
  if (tab) {
    els.tabDetail.textContent = tab.title ? tab.title + " · " + tab.url : tab.url || "Colab tab";
  } else {
    els.tabDetail.textContent = "No Colab tab yet — one-click Connect will open it";
  }
  els.tabWarning.textContent = "";
  els.tabWarning.hidden = true;

  renderSessionsList();
  renderError();
  updateLocalControls();
}

async function refresh() {
  try {
    const resp = await chrome.runtime.sendMessage({ type: "get_popup_state" });
    if (resp && resp.ok && resp.state) render(resp.state);
  } catch {}
}

async function refreshLocal() {
  if (localDiscoverBusy) return;
  localDiscoverBusy = true;
  const seq = ++localDiscoverSeq;
  try {
    const serverUrl = els.serverUrl.value.trim() || DEFAULT_LOCAL_SERVER;
    const resp = await chrome.runtime.sendMessage({ type: "discover_local", serverUrl });
    if (seq !== localDiscoverSeq) return;
    if (resp && resp.ok) {
      localInfo = resp;
      if (resp.serverUrl) els.serverUrl.value = resp.serverUrl;
    } else {
      localInfo = {
        ok: false,
        status: resp && resp.status,
        code: (resp && resp.code) || "",
        error: (resp && resp.error) || "Not reachable",
      };
    }
  } catch (e) {
    localInfo = { ok: false, error: String((e && e.message) || e) };
  } finally {
    localDiscoverBusy = false;
    updateLocalControls();
  }
}

async function onLocalConnect() {
  const accountId = els.localAccount.value;
  const selected = els.localAccount.selectedOptions && els.localAccount.selectedOptions[0];
  const accountEmail = selected ? selected.dataset.email || "" : "";
  if (!accountId) {
    setActionError("请先在 ColabHive 添加并选择一个 Google Colab 账号。");
    return;
  }
  localBusy = true;
  setActionError("");
  updateLocalControls();
  try {
    const resp = await chrome.runtime.sendMessage({
      type: "local_connect",
      serverUrl: els.serverUrl.value.trim() || DEFAULT_LOCAL_SERVER,
      accountId,
      accountEmail,
    });
    if (!resp || !resp.ok) {
      setActionError((resp && resp.error) || "Local connect failed");
      return;
    }
    await refresh();
    void refreshLocal();
    // Auto-select next unconnected healthy account so adding multiple accounts is 1 click each!
    const accounts = localInfo && localInfo.ok && Array.isArray(localInfo.accounts) ? localInfo.accounts : [];
    const nextId = pickPreferredAccountId(accounts);
    if (nextId && nextId !== accountId) {
      els.localAccount.value = nextId;
    }
  } catch (e) {
    setActionError(String((e && e.message) || e));
  } finally {
    localBusy = false;
    updateLocalControls();
  }
}

async function onDisconnect() {
  els.disconnect.disabled = true;
  try {
    await chrome.runtime.sendMessage({ type: "disconnect", accountId: "" });
    setActionError("");
    await refresh();
    void refreshLocal();
  } catch {}
  els.disconnect.disabled = false;
}

els.localConnect.addEventListener("click", onLocalConnect);
els.localAccount.addEventListener("change", () => {
  setActionError("");
  updateLocalControls();
});
els.disconnect.addEventListener("click", onDisconnect);
els.serverUrl.addEventListener("input", () => {
  if (serverInputDebounce) clearTimeout(serverInputDebounce);
  serverInputDebounce = setTimeout(() => {
    serverInputDebounce = null;
    void refreshLocal();
  }, 450);
});

chrome.runtime.onMessage.addListener((msg) => {
  if (!msg || msg.target !== "popup" || msg.type !== "state_changed") return;
  if (msg.state) render(msg.state);
});

refresh();
refreshLocal();
pollTimer = setInterval(refresh, 1500);
localPollTimer = setInterval(() => {
  if (!localBusy) void refreshLocal();
}, 3000);
window.addEventListener("unload", () => {
  if (pollTimer) clearInterval(pollTimer);
  if (localPollTimer) clearInterval(localPollTimer);
});
