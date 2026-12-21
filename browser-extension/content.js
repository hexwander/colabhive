// Isolated-world relay between the MAIN-world Colab page agent and the extension
// background/offscreen WebSocket bridge. It never reads Google cookies.
(() => {
  "use strict";
  if (globalThis.__colabhiveContentRelayLoaded) return;
  globalThis.__colabhiveContentRelayLoaded = true;

  const AGENT_SOURCE = "colabhive-page-agent";
  const HOST_SOURCE = "colabhive-host";

  window.addEventListener("message", (ev) => {
    if (ev.source !== window) return;
    const data = ev.data;
    if (!data || data.source !== AGENT_SOURCE || !data.payload) return;
    try {
      chrome.runtime.sendMessage({ type: "agent_message", payload: data.payload }).catch(() => {});
    } catch {}
  });

  chrome.runtime.onMessage.addListener((msg, _sender, sendResponse) => {
    if (!msg || msg.type !== "host_message") return false;
    try {
      window.postMessage({ source: HOST_SOURCE, payload: msg.payload }, "*");
      sendResponse({ ok: true });
    } catch (e) {
      sendResponse({ ok: false, error: String(e) });
    }
    return true;
  });

  const announce = () => {
    try {
      chrome.runtime.sendMessage({ type: "colab_page_ready", url: location.href }).catch(() => {});
    } catch {}
  };
  announce();
  window.addEventListener("pageshow", announce);
})();
