// ColabHive Browser Connector service worker (multi-account concurrent bridge).
// Routes messages between per-account Colab notebook tabs, the offscreen WebSocket manager,
// and the popup UI so one browser can hold multiple signed-in Google accounts simultaneously.
"use strict";

const CONFIG_KEY = "colabhive_bridge_config";
const STATUS_KEY = "colabhive_bridge_status";
const LOCAL_PREF_KEY = "colabhive_local_pref";
const CONFIG_MAP_KEY = "colabhive_bridge_configs_v2";
const STATUS_MAP_KEY = "colabhive_bridge_statuses_v2";
const LOCAL_PREFS_KEY = "colabhive_local_prefs_v2";
const AUTHUSER_MAP_KEY = "colabhive_authuser_map";
const TAB_BINDINGS_KEY = "colabhive_tab_bindings_v1";
const OFFSCREEN_URL = "offscreen.html";
const DEFAULT_LOCAL_SERVER = "http://127.0.0.1:7860";
// The Colab root `/` is a notebook-list/welcome page without a connect button.
// Browser grabbing needs a real notebook workspace, so always open empty.ipynb.
const COLAB_NOTEBOOK_URL = "https://colab.research.google.com/notebooks/empty.ipynb";

let creatingOffscreen = null;
let bgCmdSeq = 0;
let runtimeStateLoaded = false;
let runtimeStateLoadPromise = null;
const pendingAgentRequests = new Map();
const syncedScriptTabs = new Set();
const tabByAccount = new Map(); // accountId -> tabId
const accountByTab = new Map(); // tabId -> accountId
const connectingAccounts = new Set(); // accountId currently running localConnect
let bridgeStatuses = {}; // accountId -> { accountId, accountEmail, connected, status, connectionId, error, updatedAt }

function sessionStorageArea() {
  return chrome.storage && chrome.storage.session ? chrome.storage.session : chrome.storage.local;
}

async function persistTabBindings() {
  const obj = {};
  for (const [accId, tabId] of tabByAccount.entries()) {
    if (accId && typeof tabId === "number") {
      obj[accId] = tabId;
    }
  }
  await sessionStorageArea()
    .set({ [TAB_BINDINGS_KEY]: obj })
    .catch(() => {});
}

// Re-hydrate in-memory routing maps (`tabByAccount`, `accountByTab`, `bridgeStatuses`) whenever
// Chrome's MV3 Service Worker wakes from ~30s idle suspension so multi-account grab results and
// tab routing never drop or target the wrong account tab.
async function ensureRuntimeStateLoaded() {
  if (runtimeStateLoaded) return;
  if (!runtimeStateLoadPromise) {
    runtimeStateLoadPromise = (async () => {
      try {
        const [localStored, sessionStored] = await Promise.all([
          chrome.storage.local.get([STATUS_MAP_KEY]).catch(() => ({})),
          sessionStorageArea().get([TAB_BINDINGS_KEY]).catch(() => ({})),
        ]);
        if (localStored[STATUS_MAP_KEY] && typeof localStored[STATUS_MAP_KEY] === "object") {
          bridgeStatuses = { ...localStored[STATUS_MAP_KEY], ...bridgeStatuses };
        }
        const savedTabs = sessionStored[TAB_BINDINGS_KEY];
        if (savedTabs && typeof savedTabs === "object") {
          for (const [accId, rawTabId] of Object.entries(savedTabs)) {
            const tabId = Number(rawTabId);
            if (!accId || !Number.isFinite(tabId) || tabId <= 0) continue;
            if (!tabByAccount.has(accId) && !accountByTab.has(tabId)) {
              tabByAccount.set(accId, tabId);
              accountByTab.set(tabId, accId);
            }
          }
        }
      } catch {}
      runtimeStateLoaded = true;
    })();
  }
  await runtimeStateLoadPromise;
}

function normalizeServerBase(raw) {
  return String(raw || "").trim().replace(/\/+$/, "");
}

function normalizeEmail(raw) {
  return String(raw || "").trim().toLowerCase();
}

function accountKey(accountId, accountEmail) {
  const id = String(accountId || "").trim();
  if (id) return id;
  return normalizeEmail(accountEmail) || "__default__";
}

function sleep(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

async function loadConfigsMap() {
  try {
    const obj = await chrome.storage.local.get([CONFIG_MAP_KEY, CONFIG_KEY]);
    const map = obj[CONFIG_MAP_KEY] && typeof obj[CONFIG_MAP_KEY] === "object" ? { ...obj[CONFIG_MAP_KEY] } : {};
    if (Object.keys(map).length === 0 && obj[CONFIG_KEY] && obj[CONFIG_KEY].code) {
      const legacy = obj[CONFIG_KEY];
      const key = accountKey(legacy.accountId, legacy.accountEmail);
      map[key] = { ...legacy, accountId: legacy.accountId || key };
    }
    return map;
  } catch {
    return {};
  }
}

async function saveConfigForAccount(accountId, cfg) {
  const key = accountKey(accountId, cfg && cfg.accountEmail);
  const map = await loadConfigsMap();
  if (cfg) map[key] = { ...cfg, accountId: cfg.accountId || key };
  else delete map[key];
  await chrome.storage.local.set({ [CONFIG_MAP_KEY]: map }).catch(() => {});
  if (Object.keys(map).length === 0) {
    await chrome.storage.local.remove(CONFIG_KEY).catch(() => {});
  }
}

async function clearAllConfigs() {
  await chrome.storage.local.remove([CONFIG_MAP_KEY, CONFIG_KEY]).catch(() => {});
}

async function loadLocalPrefs() {
  try {
    const obj = await chrome.storage.local.get([LOCAL_PREFS_KEY, LOCAL_PREF_KEY]);
    const stored = obj[LOCAL_PREFS_KEY];
    if (stored && typeof stored === "object") {
      return {
        serverUrl: normalizeServerBase(stored.serverUrl) || DEFAULT_LOCAL_SERVER,
        accounts: stored.accounts && typeof stored.accounts === "object" ? { ...stored.accounts } : {},
      };
    }
    const legacy = obj[LOCAL_PREF_KEY];
    if (legacy && legacy.accountId) {
      return {
        serverUrl: normalizeServerBase(legacy.serverUrl) || DEFAULT_LOCAL_SERVER,
        accounts: {
          [legacy.accountId]: {
            accountId: legacy.accountId,
            accountEmail: legacy.accountEmail || "",
          },
        },
      };
    }
  } catch {}
  return { serverUrl: DEFAULT_LOCAL_SERVER, accounts: {} };
}

async function saveLocalPrefAccount(serverUrl, accountId, accountEmail) {
  const prefs = await loadLocalPrefs();
  if (serverUrl) prefs.serverUrl = normalizeServerBase(serverUrl) || DEFAULT_LOCAL_SERVER;
  if (accountId) {
    prefs.accounts[accountId] = {
      accountId,
      accountEmail: String(accountEmail || ""),
    };
  }
  await chrome.storage.local
    .set({
      [LOCAL_PREFS_KEY]: prefs,
      [LOCAL_PREF_KEY]: {
        serverUrl: prefs.serverUrl,
        accountId: accountId || "",
        accountEmail: accountEmail || "",
      },
    })
    .catch(() => {});
}

async function removeLocalPrefAccount(accountId) {
  const prefs = await loadLocalPrefs();
  if (accountId) {
    delete prefs.accounts[accountId];
  } else {
    prefs.accounts = {};
  }
  await chrome.storage.local.set({ [LOCAL_PREFS_KEY]: prefs }).catch(() => {});
  if (Object.keys(prefs.accounts).length === 0) {
    await chrome.storage.local.remove(LOCAL_PREF_KEY).catch(() => {});
  }
}

function summarizeBridgeStatus() {
  const list = Object.values(bridgeStatuses);
  const connectedList = list.filter((s) => s && s.connected);
  const connectingList = list.filter((s) => s && !s.connected && s.status === "connecting");
  const errorList = list.filter((s) => s && !s.connected && s.status === "error" && s.error);
  const primary = connectedList[0] || connectingList[0] || errorList[0] || list[0] || null;
  let status = "disconnected";
  if (connectedList.length > 0) status = "connected";
  else if (connectingList.length > 0) status = "connecting";
  else if (errorList.length > 0) status = "error";
  return {
    connected: connectedList.length > 0,
    connectedCount: connectedList.length,
    connectingCount: connectingList.length,
    status,
    accountEmail: primary ? primary.accountEmail || "" : "",
    connectionId: primary ? primary.connectionId || "" : "",
    error: connectedList.length === 0 && errorList.length > 0 ? errorList[0].error || "" : "",
    updatedAt: primary ? primary.updatedAt || 0 : 0,
  };
}

async function persistStatuses() {
  const summary = summarizeBridgeStatus();
  await chrome.storage.local
    .set({
      [STATUS_MAP_KEY]: bridgeStatuses,
      [STATUS_KEY]: summary,
    })
    .catch(() => {});
}

async function saveAccountStatus(accountId, patch) {
  const key = accountKey(accountId, patch && patch.accountEmail);
  if (patch && patch.removed) {
    delete bridgeStatuses[key];
  } else {
    const prev = bridgeStatuses[key] || {
      accountId: key,
      accountEmail: "",
      connected: false,
      status: "disconnected",
      connectionId: "",
      error: "",
    };
    bridgeStatuses[key] = {
      ...prev,
      ...patch,
      accountId: key,
      updatedAt: Date.now(),
    };
  }
  await persistStatuses();
}

function bindAccountTab(accountId, tabId) {
  const key = String(accountId || "").trim();
  if (!key || typeof tabId !== "number") return;
  const oldTab = tabByAccount.get(key);
  if (typeof oldTab === "number" && oldTab !== tabId && accountByTab.get(oldTab) === key) {
    accountByTab.delete(oldTab);
  }
  const oldOwner = accountByTab.get(tabId);
  if (oldOwner && oldOwner !== key && tabByAccount.get(oldOwner) === tabId) {
    tabByAccount.delete(oldOwner);
  }
  tabByAccount.set(key, tabId);
  accountByTab.set(tabId, key);
  void persistTabBindings();
}

function unbindAccountTab(accountId) {
  const key = String(accountId || "").trim();
  if (!key) return;
  const oldTab = tabByAccount.get(key);
  if (typeof oldTab === "number" && accountByTab.get(oldTab) === key) {
    accountByTab.delete(oldTab);
  }
  tabByAccount.delete(key);
  void persistTabBindings();
}

function isTabClaimedByOther(tabId, accountId) {
  const owner = accountByTab.get(tabId);
  if (!owner || owner === accountId) return false;
  const st = bridgeStatuses[owner];
  if (st && (st.connected || st.status === "connecting")) return true;
  if (connectingAccounts.has(owner)) return true;
  return false;
}

async function discoverLocal(serverUrl) {
  const base = normalizeServerBase(serverUrl) || DEFAULT_LOCAL_SERVER;
  if (!/^https?:\/\//i.test(base)) {
    return { ok: false, error: "Server URL must start with http:// or https://" };
  }
  try {
    const res = await fetch(base + "/api/v1/browser-bridge/local/accounts", {
      method: "GET",
      headers: {
        Accept: "application/json",
        "X-ColabHive-Extension": "1",
      },
      cache: "no-store",
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) {
      return {
        ok: false,
        status: res.status,
        code: data.code || "",
        error: data.error || data.message || `HTTP ${res.status}`,
      };
    }
    return {
      ok: true,
      serverUrl: base,
      enabled: Boolean(data.enabled),
      accounts: Array.isArray(data.accounts) ? data.accounts : [],
    };
  } catch (e) {
    return { ok: false, error: String((e && e.message) || e) };
  }
}

async function ensureOffscreen() {
  if (!chrome.offscreen) {
    throw new Error("chrome.offscreen API unavailable (Chrome/Edge 109+ required)");
  }
  let exists = false;
  if (chrome.offscreen.hasDocument) {
    try {
      exists = await chrome.offscreen.hasDocument();
    } catch {}
  }
  if (exists) return;
  if (!creatingOffscreen) {
    creatingOffscreen = (async () => {
      try {
        await chrome.offscreen.createDocument({
          url: OFFSCREEN_URL,
          reasons: ["WORKERS"],
          justification: "Maintain the ColabHive Browser Bridge WebSocket connections while Colab runs",
        });
      } catch (e) {
        const msg = String((e && e.message) || e);
        if (!/already exists|single offscreen/i.test(msg)) throw e;
      } finally {
        creatingOffscreen = null;
      }
    })();
  }
  await creatingOffscreen;
}

function sendToOffscreen(msg) {
  try {
    chrome.runtime.sendMessage({ target: "offscreen", ...msg }).catch(() => {});
  } catch {}
}

async function sendToOffscreenWithAck(msg, retries = 12) {
  for (let i = 0; i < retries; i++) {
    try {
      const resp = await chrome.runtime.sendMessage({ target: "offscreen", ...msg });
      if (resp && resp.ok) return true;
    } catch {}
    await sleep(150);
  }
  return false;
}

function sendSyntheticAgentError(accountId, id, code, message) {
  sendToOffscreen({
    type: "agent_message",
    account_id: accountId || "",
    payload: {
      kind: "colabhive_agent_res",
      id,
      ok: false,
      error: { code: code || "page_error", message: message || "page agent unavailable" },
    },
  });
}

async function ensureColabScripts(tabId) {
  if (typeof tabId !== "number" || !chrome.scripting) return false;
  try {
    await chrome.scripting.executeScript({
      target: { tabId },
      files: ["agent.js"],
      world: "MAIN",
    });
    await chrome.scripting.executeScript({
      target: { tabId },
      files: ["content.js"],
    });
    syncedScriptTabs.add(tabId);
    return true;
  } catch {
    return false;
  }
}

function isColabNotebookUrl(raw) {
  try {
    const u = new URL(String(raw || ""));
    if (u.hostname !== "colab.research.google.com") return false;
    const p = u.pathname || "/";
    return p !== "/" && p !== "";
  } catch {
    return false;
  }
}

async function waitForTabComplete(tabId, timeoutMs) {
  const deadline = Date.now() + (timeoutMs || 15000);
  while (Date.now() < deadline) {
    try {
      const tab = await chrome.tabs.get(tabId);
      if (tab && tab.status === "complete") return tab;
    } catch {
      return null;
    }
    await sleep(300);
  }
  return null;
}

function colabNotebookURL(authuser) {
  if (authuser === undefined || authuser === null || String(authuser) === "") {
    return COLAB_NOTEBOOK_URL;
  }
  return COLAB_NOTEBOOK_URL + "?authuser=" + encodeURIComponent(String(authuser));
}

function authuserFromURL(raw) {
  try {
    const u = new URL(String(raw || ""));
    const v = u.searchParams.get("authuser");
    return v === null ? "" : v;
  } catch {
    return "";
  }
}

async function loadAuthuserMap() {
  try {
    const obj = await chrome.storage.local.get(AUTHUSER_MAP_KEY);
    const map = obj[AUTHUSER_MAP_KEY];
    return map && typeof map === "object" ? map : {};
  } catch {
    return {};
  }
}

async function saveAuthuserMap(map) {
  try {
    await chrome.storage.local.set({ [AUTHUSER_MAP_KEY]: map });
  } catch {}
}

async function sendHostMessageToTab(tabId, payload) {
  try {
    await chrome.tabs.sendMessage(tabId, { type: "host_message", payload });
    return true;
  } catch {
    const injected = await ensureColabScripts(tabId);
    if (!injected) return false;
    await sleep(250);
    try {
      await chrome.tabs.sendMessage(tabId, { type: "host_message", payload });
      return true;
    } catch {
      return false;
    }
  }
}

function queryTabAgent(tabId, cmd, timeoutMs) {
  const id = `bg_${Date.now().toString(36)}_${++bgCmdSeq}`;
  return new Promise((resolve) => {
    const timer = setTimeout(() => {
      pendingAgentRequests.delete(id);
      resolve(null);
    }, timeoutMs || 3000);
    pendingAgentRequests.set(id, {
      timer,
      resolve: (payload) => {
        clearTimeout(timer);
        resolve(payload && payload.ok ? payload.data : null);
      },
    });
    sendHostMessageToTab(tabId, { kind: "colabhive_host_cmd", id, cmd }).then((sent) => {
      if (sent) return;
      const ent = pendingAgentRequests.get(id);
      if (ent) {
        clearTimeout(ent.timer);
        pendingAgentRequests.delete(id);
        resolve(null);
      }
    });
  });
}

// Multi-account Google profiles select the active account with `?authuser=N`.
// Probe the lightweight DOM identity command (0..5) and cache email -> index so
// each connected account automatically lands on its own Google account tab.
async function alignColabAuthuser(tabId, desiredEmail) {
  const want = normalizeEmail(desiredEmail);
  if (!want) return false;
  const map = await loadAuthuserMap();
  const cached = map[want];

  const tryIndex = async (idx) => {
    try {
      await chrome.tabs.update(tabId, { url: colabNotebookURL(idx) });
    } catch {
      return false;
    }
    await waitForTabComplete(tabId, 15000);
    await sleep(350);
    await ensureColabScripts(tabId);
    const idn = await queryTabAgent(tabId, "identity", 2500);
    return Boolean(idn && normalizeEmail(idn.email) === want);
  };

  let identity = await queryTabAgent(tabId, "identity", 2500);
  if (identity && normalizeEmail(identity.email) === want) {
    const current = authuserFromURL(identity.url);
    if (current !== "" && String(map[want] || "") !== current) {
      map[want] = current;
      await saveAuthuserMap(map);
    }
    return true;
  }
  if (cached !== undefined && cached !== null && String(cached) !== "") {
    if (await tryIndex(cached)) return true;
  }
  if (!identity || !normalizeEmail(identity.email)) return false;
  for (let i = 0; i < 6; i++) {
    if (String(i) === String(cached)) continue;
    if (await tryIndex(i)) {
      map[want] = String(i);
      await saveAuthuserMap(map);
      return true;
    }
  }
  return false;
}

async function resolveTabForAccount(accountId) {
  const key = String(accountId || "").trim();
  if (key && tabByAccount.has(key)) {
    const tid = tabByAccount.get(key);
    try {
      await chrome.tabs.get(tid);
      return tid;
    } catch {
      unbindAccountTab(key);
    }
  }
  // Fallback only if there is an unclaimed Colab tab when single-account.
  try {
    const tabs = await chrome.tabs.query({ url: "https://colab.research.google.com/*" });
    const free = (Array.isArray(tabs) ? tabs : []).filter(
      (t) => typeof t.id === "number" && !isTabClaimedByOther(t.id, key),
    );
    if (free.length > 0) {
      const nb = free.find((t) => isColabNotebookUrl(t.url || "")) || free[0];
      if (key) bindAccountTab(key, nb.id);
      return nb.id;
    }
  } catch {}
  return null;
}

async function ensureColabTabForAccount(accountId, createIfMissing, desiredEmail) {
  const key = accountKey(accountId, desiredEmail);
  const want = normalizeEmail(desiredEmail);
  let tabId = null;

  // 1. Reuse existing bound tab for this exact account if still alive.
  if (tabByAccount.has(key)) {
    const existingId = tabByAccount.get(key);
    try {
      await chrome.tabs.get(existingId);
      tabId = existingId;
    } catch {
      unbindAccountTab(key);
    }
  }

  // 2. Otherwise inspect unclaimed Colab tabs; prefer one already signed in as desiredEmail.
  if (tabId == null) {
    try {
      const tabs = await chrome.tabs.query({ url: "https://colab.research.google.com/*" });
      const unclaimed = (Array.isArray(tabs) ? tabs : []).filter(
        (t) => typeof t.id === "number" && !isTabClaimedByOther(t.id, key),
      );
      if (unclaimed.length > 0) {
        if (want) {
          for (const t of unclaimed) {
            if (isColabNotebookUrl(t.url || "")) {
              if (!syncedScriptTabs.has(t.id)) await ensureColabScripts(t.id);
              const idn = await queryTabAgent(t.id, "identity", 1800);
              if (idn && normalizeEmail(idn.email) === want) {
                tabId = t.id;
                break;
              }
            }
          }
        }
        if (tabId == null) {
          const nb = unclaimed.find((t) => isColabNotebookUrl(t.url || "")) || unclaimed[0];
          tabId = nb.id;
        }
      }
    } catch {}
  }

  // 3. Create a dedicated background Colab notebook tab (active: false keeps popup open!).
  if (tabId == null && createIfMissing) {
    try {
      const map = await loadAuthuserMap();
      const cachedIdx = want ? map[want] : "";
      const hasOtherTabs = tabByAccount.size > 0;
      const tab = await chrome.tabs.create({
        url: colabNotebookURL(cachedIdx),
        active: !hasOtherTabs,
      });
      if (tab && typeof tab.id === "number") {
        tabId = tab.id;
        await waitForTabComplete(tabId, 15000);
      }
    } catch {}
  }

  if (tabId != null) {
    bindAccountTab(key, tabId);
    try {
      const tab = await chrome.tabs.get(tabId);
      if (tab && !isColabNotebookUrl(tab.url || "")) {
        const map = await loadAuthuserMap();
        const cachedIdx = want ? map[want] : "";
        await chrome.tabs.update(tabId, { url: colabNotebookURL(cachedIdx) });
        await waitForTabComplete(tabId, 15000);
      } else if (tab && tab.status !== "complete") {
        await waitForTabComplete(tabId, 15000);
      }
      await chrome.tabs.update(tabId, { autoDiscardable: false });
      if (!syncedScriptTabs.has(tabId)) {
        await ensureColabScripts(tabId);
      }
    } catch {}
    if (desiredEmail) {
      try {
        await alignColabAuthuser(tabId, desiredEmail);
      } catch {}
    }
  }
  return tabId;
}

async function localConnect(serverUrl, accountId, accountEmail) {
  const base = normalizeServerBase(serverUrl) || DEFAULT_LOCAL_SERVER;
  if (!/^https?:\/\//i.test(base)) {
    return { ok: false, error: "Server URL must start with http:// or https://" };
  }
  const key = accountKey(accountId, accountEmail);
  if (connectingAccounts.has(key)) {
    return { ok: false, error: "该账号正在连接中，请稍候… / Account connection already in progress." };
  }
  connectingAccounts.add(key);
  try {
    const wantEmail = normalizeEmail(accountEmail);
    await saveConfigForAccount(key, null);
    await saveAccountStatus(key, {
      accountEmail: String(accountEmail || ""),
      connected: false,
      status: "connecting",
      connectionId: "",
      error: "",
    });
    await broadcastState();

    // 1. Open/claim a dedicated Colab notebook tab for THIS account and align its authuser.
    const tabId = await ensureColabTabForAccount(key, true, accountEmail);
    if (tabId == null) {
      const err =
        "无法打开 colab.research.google.com 标签页，请手动打开并登录 Google 账号后重试。 / Could not open a Colab notebook tab.";
      await saveAccountStatus(key, { connected: false, status: "error", error: err });
      await broadcastState();
      return { ok: false, error: err };
    }
    let detectedEmail = "";
    for (let attempt = 0; attempt < 5; attempt++) {
      const idn = await queryTabAgent(tabId, "identity", 2500);
      detectedEmail = normalizeEmail(idn && idn.email);
      if (detectedEmail) break;
      await sleep(600);
    }
    if (wantEmail) {
      if (!detectedEmail) {
        const err = `未在 Colab 页面检测到已登录的 Google 账号（目标：${accountEmail}）。请先在浏览器登录 ${accountEmail} 后再点「一键连接」。 / Could not detect a signed-in Google email on the Colab tab (expected ${accountEmail}).`;
        await saveAccountStatus(key, { connected: false, status: "error", error: err });
        await broadcastState();
        return { ok: false, error: err };
      }
      if (detectedEmail !== wantEmail) {
        const err = `当前浏览器尚未登录 ${accountEmail}（检测到 ${detectedEmail}）；请先在 Google 账号切换菜单里添加登录 ${accountEmail} 后重试。 / Browser is signed in as ${detectedEmail}, expected ${accountEmail}.`;
        await saveAccountStatus(key, { connected: false, status: "error", error: err });
        await broadcastState();
        return { ok: false, error: err };
      }
    }

    // 2. Ensure the offscreen WebSocket host document exists.
    try {
      await ensureOffscreen();
    } catch (e) {
      const err = String((e && e.message) || e);
      await saveAccountStatus(key, { connected: false, status: "error", error: err });
      await broadcastState();
      return { ok: false, error: err };
    }

    // 3. Mint a single-use pairing code bound to this extension origin + account.
    let res;
    let data = {};
    try {
      res = await fetch(base + "/api/v1/browser-bridge/local/pair", {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          Accept: "application/json",
          "X-ColabHive-Extension": "1",
        },
        body: JSON.stringify({
          account_id: String(accountId || "").trim(),
          account_email: String(accountEmail || "").trim(),
        }),
      });
      data = await res.json().catch(() => ({}));
    } catch (e) {
      const err = String((e && e.message) || e);
      await saveAccountStatus(key, { connected: false, status: "error", error: err });
      await broadcastState();
      return { ok: false, error: err };
    }
    if (!res.ok) {
      const err = data.error || data.message || `HTTP ${res.status}`;
      await saveAccountStatus(key, { connected: false, status: "error", error: err });
      await broadcastState();
      return {
        ok: false,
        status: res.status,
        code: data.code || "",
        error: err,
      };
    }
    const code = String(data.code || "").trim();
    if (!code) {
      const err = "Local pairing response missing code";
      await saveAccountStatus(key, { connected: false, status: "error", error: err });
      await broadcastState();
      return { ok: false, error: err };
    }
    const resolvedAccountId = String(accountId || data.account_id || key).trim();
    const resolvedEmail = String(accountEmail || detectedEmail || "").trim();
    if (resolvedAccountId !== key) {
      bindAccountTab(resolvedAccountId, tabId);
      delete bridgeStatuses[key];
    }
    const config = {
      serverUrl: base,
      wsUrl: String(data.ws_url || "").trim(),
      code,
      autoLocal: true,
      accountId: resolvedAccountId,
      accountEmail: resolvedEmail,
    };
    await saveConfigForAccount(resolvedAccountId, config);
    await saveLocalPrefAccount(base, resolvedAccountId, resolvedEmail);
    const delivered = await sendToOffscreenWithAck({
      type: "bridge_connect",
      config,
      version: chrome.runtime.getManifest().version,
    });
    if (!delivered) {
      const err = "无法唤醒扩展后台连接器，请重试。 / Could not reach offscreen WebSocket worker; please retry.";
      await saveAccountStatus(resolvedAccountId, { connected: false, status: "error", error: err });
      await broadcastState();
      return { ok: false, error: err };
    }
    await broadcastState();
    return { ok: true, accountId: resolvedAccountId, accountEmail: resolvedEmail };
  } finally {
    connectingAccounts.delete(key);
  }
}

async function buildPopupState() {
  const [configs, prefs] = await Promise.all([loadConfigsMap(), loadLocalPrefs()]);
  const now = Date.now();
  let mutated = false;
  for (const [k, st] of Object.entries(bridgeStatuses)) {
    if (
      st &&
      !st.connected &&
      st.status === "connecting" &&
      !connectingAccounts.has(k) &&
      now - Number(st.updatedAt || 0) > 25000
    ) {
      bridgeStatuses[k] = { ...st, status: "disconnected", error: "" };
      mutated = true;
    }
  }
  if (mutated) await persistStatuses();

  const sessions = [];
  for (const st of Object.values(bridgeStatuses)) {
    if (!st) continue;
    let tabInfo = null;
    const tid = tabByAccount.get(st.accountId);
    if (typeof tid === "number") {
      try {
        const t = await chrome.tabs.get(tid);
        tabInfo = { id: t.id, url: t.url || "", title: t.title || "" };
      } catch {
        unbindAccountTab(st.accountId);
      }
    }
    sessions.push({
      accountId: st.accountId,
      accountEmail: st.accountEmail || "",
      connected: Boolean(st.connected),
      status: st.status || (st.connected ? "connected" : "disconnected"),
      connectionId: st.connectionId || "",
      error: st.error || "",
      tab: tabInfo,
    });
  }
  sessions.sort((a, b) => {
    if (a.connected !== b.connected) return a.connected ? -1 : 1;
    return (a.accountEmail || a.accountId).localeCompare(b.accountEmail || b.accountId);
  });

  let activeTab = null;
  const primaryWithTab = sessions.find((s) => s.tab);
  if (primaryWithTab) {
    activeTab = primaryWithTab.tab;
  } else {
    try {
      const tabs = await chrome.tabs.query({ url: "https://colab.research.google.com/*" });
      if (Array.isArray(tabs) && tabs.length > 0) {
        const chosen = tabs.find((t) => isColabNotebookUrl(t.url || "")) || tabs[0];
        activeTab = { id: chosen.id, url: chosen.url || "", title: chosen.title || "" };
      }
    } catch {}
  }

  const firstCfg = Object.values(configs)[0] || null;
  const firstPrefAcc = Object.values(prefs.accounts)[0] || null;
  return {
    config: firstCfg
      ? {
          serverUrl: firstCfg.serverUrl || prefs.serverUrl || DEFAULT_LOCAL_SERVER,
          wsUrl: firstCfg.wsUrl || "",
          hasCode: Boolean(firstCfg.code),
          autoLocal: Boolean(firstCfg.autoLocal),
        }
      : null,
    localPref: {
      serverUrl: prefs.serverUrl || DEFAULT_LOCAL_SERVER,
      accountId: firstPrefAcc ? firstPrefAcc.accountId : "",
      accountEmail: firstPrefAcc ? firstPrefAcc.accountEmail : "",
      accounts: Object.values(prefs.accounts),
    },
    bridge: summarizeBridgeStatus(),
    sessions,
    activeTab,
  };
}

async function broadcastState() {
  const state = await buildPopupState();
  try {
    await chrome.runtime.sendMessage({ target: "popup", type: "state_changed", state });
  } catch {}
}

async function handleMessage(msg, sender) {
  if (!msg || typeof msg !== "object") return { ok: false, error: "invalid message" };
  if (msg.target === "offscreen") return { ok: true };
  await ensureRuntimeStateLoaded();

  switch (msg.type) {
    case "colab_page_ready": {
      const tabId = sender && sender.tab && sender.tab.id;
      if (typeof tabId === "number") {
        syncedScriptTabs.add(tabId);
      }
      return { ok: true };
    }
    case "agent_message": {
      const payload = msg.payload || {};
      if (payload.kind === "colabhive_agent_res" && payload.id && pendingAgentRequests.has(payload.id)) {
        const ent = pendingAgentRequests.get(payload.id);
        pendingAgentRequests.delete(payload.id);
        ent.resolve(payload);
        return { ok: true };
      }
      const tabId = sender && sender.tab && sender.tab.id;
      if (typeof tabId === "number") {
        let owner = accountByTab.get(tabId) || "";
        if (!owner && tabByAccount.size === 1) {
          const [onlyAcc, onlyTab] = tabByAccount.entries().next().value;
          if (onlyTab === tabId) owner = onlyAcc;
        }
        if (owner) {
          sendToOffscreen({ type: "agent_message", account_id: owner, payload });
        }
      }
      return { ok: true };
    }
    case "bridge_to_agent": {
      const payload = msg.payload || {};
      const accId = String(msg.account_id || "").trim();
      const cmd = String(payload.cmd || "").toLowerCase();
      // NEVER navigate/reload or switch authuser on cancel/release: reloading the Colab tab
      // wipes the page agent's in-memory createdByAgent set and breaks cleanup of newly created VMs.
      let tabId = null;
      if (cmd === "cancel" || cmd === "release") {
        tabId = await resolveTabForAccount(accId);
        if (tabId == null) {
          sendSyntheticAgentError(accId, payload.id, "page_error", "Active Colab tab for this account is no longer open.");
          return { ok: true };
        }
      } else {
        const st = accId ? bridgeStatuses[accId] : null;
        const desiredEmail = (st && st.accountEmail) || "";
        tabId = await ensureColabTabForAccount(accId, true, desiredEmail);
        if (tabId == null) {
          sendSyntheticAgentError(accId, payload.id, "page_error", "No active Colab tab and could not open colab.research.google.com.");
          return { ok: true };
        }
      }
      try {
        await chrome.tabs.sendMessage(tabId, { type: "host_message", payload });
      } catch (e) {
        const injected = await ensureColabScripts(tabId);
        if (injected) {
          await sleep(250);
          try {
            await chrome.tabs.sendMessage(tabId, { type: "host_message", payload });
            return { ok: true };
          } catch {}
        }
        sendSyntheticAgentError(accId, payload.id, "page_error", "Could not reach Colab page: " + String((e && e.message) || e));
      }
      return { ok: true };
    }
    case "bridge_status": {
      const accId = accountKey(msg.account_id, msg.account_email);
      await saveAccountStatus(accId, {
        connected: Boolean(msg.connected),
        status: msg.status || (msg.connected ? "connected" : "disconnected"),
        accountEmail: msg.account_email || "",
        connectionId: msg.connection_id || "",
        error: msg.error || "",
        removed: Boolean(msg.removed),
      });
      if (msg.clear_config) {
        await saveConfigForAccount(accId, null);
      }
      await broadcastState();
      return { ok: true };
    }
    case "get_popup_state": {
      return { ok: true, state: await buildPopupState() };
    }
    case "offscreen_ready": {
      const configs = await loadConfigsMap();
      const ver = chrome.runtime.getManifest().version;
      for (const [accId, cfg] of Object.entries(configs)) {
        if (!cfg || !cfg.code || connectingAccounts.has(accId)) continue;
        sendToOffscreen({
          type: "bridge_connect",
          config: cfg,
          version: ver,
        });
      }
      return { ok: true };
    }
    case "discover_local": {
      return await discoverLocal(msg.serverUrl);
    }
    case "local_connect": {
      return await localConnect(msg.serverUrl, msg.accountId, msg.accountEmail);
    }
    case "disconnect": {
      const targetId = String(msg.accountId || "").trim();
      if (targetId) {
        await saveConfigForAccount(targetId, null);
        await removeLocalPrefAccount(targetId);
        sendToOffscreen({ type: "bridge_disconnect", account_id: targetId });
        unbindAccountTab(targetId);
        await saveAccountStatus(targetId, { removed: true });
      } else {
        await clearAllConfigs();
        await removeLocalPrefAccount("");
        sendToOffscreen({ type: "bridge_disconnect", account_id: "" });
        tabByAccount.clear();
        accountByTab.clear();
        await persistTabBindings();
        bridgeStatuses = {};
        await persistStatuses();
      }
      await broadcastState();
      return { ok: true };
    }
    default:
      return { ok: false, error: "unknown message type" };
  }
}

chrome.runtime.onMessage.addListener((msg, sender, sendResponse) => {
  if (!msg || typeof msg !== "object" || msg.target === "offscreen") return false;
  handleMessage(msg, sender)
    .then((resp) => {
      try {
        sendResponse(resp);
      } catch {}
    })
    .catch((err) => {
      try {
        sendResponse({ ok: false, error: String((err && err.message) || err) });
      } catch {}
    });
  return true;
});

chrome.tabs.onRemoved.addListener((tabId) => {
  void (async () => {
    await ensureRuntimeStateLoaded();
    syncedScriptTabs.delete(tabId);
    const owner = accountByTab.get(tabId);
    if (owner) {
      accountByTab.delete(tabId);
      if (tabByAccount.get(owner) === tabId) tabByAccount.delete(owner);
      await persistTabBindings();
      sendToOffscreen({ type: "active_tab_closed", account_id: owner });
    }
  })();
});

async function restoreOnStartup(allowAutoReconnect) {
  try {
    await ensureRuntimeStateLoaded();
    const stored = await chrome.storage.local.get([STATUS_MAP_KEY, STATUS_KEY]);
    if (stored[STATUS_MAP_KEY] && typeof stored[STATUS_MAP_KEY] === "object") {
      bridgeStatuses = { ...stored[STATUS_MAP_KEY] };
    }
    if (!allowAutoReconnect) {
      const now = Date.now();
      let changed = false;
      for (const [k, st] of Object.entries(bridgeStatuses)) {
        if (
          st &&
          !st.connected &&
          st.status === "connecting" &&
          !connectingAccounts.has(k) &&
          now - Number(st.updatedAt || 0) > 25000
        ) {
          bridgeStatuses[k] = { ...st, status: "disconnected", error: "" };
          changed = true;
        }
      }
      if (changed) await persistStatuses();
      return;
    }

    // Extension installed/reloaded or browser started: clear stale transient state and
    // auto-reconnect all previously saved local accounts sequentially.
    bridgeStatuses = {};
    tabByAccount.clear();
    accountByTab.clear();
    await persistTabBindings();
    await persistStatuses();

    const prefs = await loadLocalPrefs();
    const accountList = Object.values(prefs.accounts || {}).filter((a) => a && a.accountId);
    if (accountList.length > 0) {
      for (const acc of accountList) {
        const res = await localConnect(
          prefs.serverUrl || DEFAULT_LOCAL_SERVER,
          acc.accountId,
          acc.accountEmail || "",
        );
        if (!res.ok) {
          await saveConfigForAccount(acc.accountId, null);
        }
      }
      return;
    }
    await clearAllConfigs();
  } catch {}
}

chrome.runtime.onInstalled.addListener(() => {
  void restoreOnStartup(true);
});
chrome.runtime.onStartup.addListener(() => {
  void restoreOnStartup(true);
});
void restoreOnStartup(false);
