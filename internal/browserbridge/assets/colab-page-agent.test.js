// Node unit tests for pure page-agent helpers (no browser required).
"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");

function loadAgent() {
  const source = fs.readFileSync(path.join(__dirname, "colab-page-agent.js"), "utf8");
  const sent = [];
  function FakeXHR() {}
  FakeXHR.prototype.open = function () {};
  FakeXHR.prototype.send = function () {};
  const sandbox = {
    console,
    setTimeout,
    clearTimeout,
    TextEncoder,
    URL,
    crypto: globalThis.crypto,
    innerHeight: 900,
    innerWidth: 1440,
    XMLHttpRequest: FakeXHR,
    getComputedStyle: () => ({ display: "block", visibility: "visible", opacity: "1" }),
    location: {
      href: "https://colab.research.google.com/notebooks/empty.ipynb?authuser=2",
      origin: "https://colab.research.google.com",
    },
    document: {
      readyState: "complete",
      cookie: "SAPISID=test_sapisid",
      addEventListener: () => {},
      querySelector: () => null,
      dispatchEvent: () => {},
    },
    window: {
      addEventListener: () => {},
      postMessage: () => {},
      __colabhiveSend: (raw) => sent.push(raw),
    },
  };
  sandbox.window.crypto = sandbox.crypto;
  vm.runInNewContext(source, sandbox, { filename: "colab-page-agent.js" });
  const agent = sandbox.window.__colabhiveAgent;
  assert.ok(agent, "agent should be installed");
  return { agent, sent };
}

test("normalizeModel and parseAssignmentRow parse real ListAssignments row shape", () => {
  const { agent } = loadAgent();
  const t = agent._test;
  assert.equal(t.normalizeModel("NVIDIA RTX PRO 6000 Blackwell"), "G4");
  assert.equal(t.normalizeModel("gpu-a100-hm-euw4a0-abc"), "A100");
  assert.equal(t.normalizeModel("NVIDIA H100 80GB HBM3"), "H100");

  const row = [
    "gpu-a100-s-ut-usc1f0-19c2rpnyssv8z",
    1,
    1,
    "A100",
    ["eyJhbGciOiJFUzI1NiJ9.payload.sig"],
    ["3600"],
    "https://8080-gpu-a100-s-ut-usc1f0-19c2rpnyssv8z-f.us-central1.prod.r.colab.dev",
    ["3600"],
    0,
    null,
    3,
    "",
    "nbh",
  ];
  const parsed = t.parseAssignmentRow(row);
  assert.equal(parsed.managedId, row[0]);
  assert.equal(parsed.model, "A100");
  assert.equal(parsed.shape, "standard");
  assert.equal(parsed.proxyToken, "eyJhbGciOiJFUzI1NiJ9.payload.sig");
  assert.equal(parsed.proxyUrl, row[6]);
  assert.equal(parsed.tokenExpiresInSec, 3600);

  const hm = t.parseAssignmentRow([
    "gpu-a100-hm-euw4a0-xyz", 1, 2, "A100", ["tok_hm"], ["3600"], "https://hm.example", ["3600"],
  ]);
  assert.equal(hm.shape, "high_ram");
  assert.equal(hm.proxyToken, "tok_hm");
  assert.equal(t.parseAssignmentRow("not-a-row"), null);
});

test("CreateAssignment guard blocks wrong model/shape and allows exact target", () => {
  const { agent } = loadAgent();
  const t = agent._test;
  const g = agent._state.guard;
  g.mode = "grab";
  g.allowedModel = "A100";
  g.allowedShape = 2;
  g.at = Date.now();
  const url = "https://colab.clients6.google.com/$rpc/google.internal.colab.v1.RuntimeService/CreateAssignment";
  const okBody = JSON.stringify(["nbh", null, null, null, null, 1, "A100", 2, null]);
  const wrongModel = JSON.stringify(["nbh", null, null, null, null, 1, "L4", 1, null]);
  const wrongShape = JSON.stringify(["nbh", null, null, null, null, 1, "A100", 1, null]);
  assert.equal(t.guardReason(url, okBody), null);
  assert.match(t.guardReason(url, wrongModel), /model_mismatch/);
  assert.match(t.guardReason(url, wrongShape), /shape_mismatch/);
  assert.equal(t.guardReason("https://example.com/other", wrongModel), null);
  g.mode = "cooldown";
  assert.match(t.guardReason(url, okBody), /cooldown/);
  g.mode = "off";
  assert.equal(t.guardReason(url, wrongModel), null);
});

test("validateAssignment enforces A100 shape, proxy metadata, and min VRAM", () => {
  const { agent } = loadAgent();
  const t = agent._test;
  const good = {
    managedId: "gpu-a100-hm-x",
    model: "A100",
    shape: "high_ram",
    proxyUrl: "https://8080-gpu-a100-hm-x.prod.r.colab.dev",
    proxyToken: "tok",
    tokenExpiresInSec: 3600,
  };
  const ok = t.validateAssignment(good, "A100", "high_ram", 80);
  assert.equal(ok.ok, true);
  assert.equal(ok.vram, 80);

  const wrongShape = t.validateAssignment({ ...good, shape: "standard", managedId: "gpu-a100-s-x" }, "A100", "high_ram", 80);
  assert.equal(wrongShape.ok, false);
  assert.match(wrongShape.reason, /expected high_ram/);

  const missingProxy = t.validateAssignment({ ...good, proxyToken: "" }, "A100", "high_ram", 80);
  assert.equal(missingProxy.ok, false);
  assert.match(missingProxy.reason, /proxy/);

  const g4 = {
    managedId: "gpu-g4-s-x",
    model: "G4",
    shape: "standard",
    proxyUrl: "https://g4.example",
    proxyToken: "tok",
  };
  assert.equal(t.validateAssignment(g4, "G4", "high_ram", 0).ok, true);
  assert.equal(t.validateAssignment(g4, "G4", "high_ram", 96).ok, true);

  // P0-1: G4 request with allowed fallback ["G4", "A100"] accepts Google's A100 80GB fallback
  // while still rejecting unwanted L4/T4 downgrades or A100 40GB when min_vram_gb > 40.
  const fbA100 = t.validateAssignment(good, "G4", "high_ram", 40, ["G4", "A100"], Date.now());
  assert.equal(fbA100.ok, true);
  assert.equal(fbA100.accelerator, "A100");
  assert.equal(fbA100.shape, "high_ram");
  assert.equal(fbA100.vram, 80);

  const fbA100SmallRejected = t.validateAssignment(
    { ...good, shape: "standard", managedId: "gpu-a100-s-x" },
    "G4",
    "high_ram",
    80,
    ["G4", "A100"],
    Date.now(),
  );
  assert.equal(fbA100SmallRejected.ok, false);

  const fbL4Rejected = t.validateAssignment(
    { ...good, model: "L4", shape: "standard", managedId: "gpu-l4-s-x" },
    "G4",
    "high_ram",
    0,
    ["G4", "A100"],
    Date.now(),
  );
  assert.equal(fbL4Rejected.ok, false);
});

test("stale lastResources from prior T4/L4 runtime does not poison inferVram for new G4/A100 job", () => {
  const { agent } = loadAgent();
  const t = agent._test;
  const oldAt = Date.now() - 60000;
  agent._state.net.lastResources = { gpuNames: ["NVIDIA L4"], maxVramGiB: 24, at: oldAt };
  const jobStartedAt = Date.now();
  const g4 = {
    managedId: "gpu-g4-s-new",
    model: "G4",
    shape: "high_ram",
    proxyUrl: "https://8080-gpu-g4-s-new.prod.r.colab.dev",
    proxyToken: "tok",
  };
  const res = t.validateAssignment(g4, "G4", "high_ram", 80, ["G4", "A100"], jobStartedAt);
  assert.equal(res.ok, true);
  assert.equal(res.vram, 96);

  // Guard allows fallback A100 High-RAM when allowedModels includes A100, still blocks L4 and A100 40GB for minVram=80.
  const g = agent._state.guard;
  g.mode = "grab";
  g.allowedModel = "G4";
  g.allowedModels = ["G4", "A100"];
  g.allowedShape = 1;
  g.minVram = 80;
  g.at = Date.now();
  const url = "https://colab.clients6.google.com/$rpc/google.internal.colab.v1.RuntimeService/CreateAssignment";
  assert.equal(t.guardReason(url, JSON.stringify(["nbh", null, null, null, null, 1, "G4", 1, null])), null);
  assert.equal(t.guardReason(url, JSON.stringify(["nbh", null, null, null, null, 1, "A100", 2, null])), null);
  assert.match(t.guardReason(url, JSON.stringify(["nbh", null, null, null, null, 1, "A100", 1, null])), /shape_mismatch/);
  assert.match(t.guardReason(url, JSON.stringify(["nbh", null, null, null, null, 1, "L4", 1, null])), /model_mismatch/);
});

test("agent receives ping command and responds through host binding", async () => {
  const { agent, sent } = loadAgent();
  agent.receive({ kind: "colabhive_host_cmd", id: "ping_1", cmd: "ping" });
  await new Promise((r) => setTimeout(r, 20));
  const response = sent
    .map((raw) => JSON.parse(raw))
    .find((m) => m.kind === "colabhive_agent_res" && m.id === "ping_1");
  assert.ok(response, "expected ping response");
  assert.equal(response.ok, true);
  assert.equal(response.data.pong, true);
  assert.equal(response.data.version, "1.1.1");
});

test("parseAssignmentRow extracts nested RuntimeProxyInfo in row[4] and parseTunAssignmentsPayload parses named JSON", () => {
  const { agent } = loadAgent();
  const t = agent._test;

  const nestedRow = [
    "gpu-g4-s-ut-usw4a0-abc123",
    1,
    1,
    "G4",
    ["eyJhbGciOiJFUzI1NiJ9.nested.token", "3600", "https://8080-gpu-g4-s-ut-usw4a0-abc123-a.us-west4.prod.r.colab.dev"],
    null,
    "nbh_not_a_url",
  ];
  const parsed = t.parseAssignmentRow(nestedRow);
  assert.equal(parsed.managedId, "gpu-g4-s-ut-usw4a0-abc123");
  assert.equal(parsed.model, "G4");
  assert.equal(parsed.proxyToken, "eyJhbGciOiJFUzI1NiJ9.nested.token");
  assert.equal(parsed.proxyUrl, "https://8080-gpu-g4-s-ut-usw4a0-abc123-a.us-west4.prod.r.colab.dev");
  assert.equal(parsed.tokenExpiresInSec, 3600);

  const tun = t.parseTunAssignmentsPayload({
    assignments: [
      {
        endpoint: "gpu-g4-s-ut-usw4a0-tun99",
        accelerator: "G4",
        machineShape: 1,
        runtimeProxyInfo: {
          token: "tok_tun_xyz",
          tokenExpiresInSeconds: "3600",
          url: "https://8080-gpu-g4-s-ut-usw4a0-tun99-a.us-west4.prod.r.colab.dev",
        },
      },
    ],
  });
  assert.equal(tun.length, 1);
  assert.equal(tun[0].managedId, "gpu-g4-s-ut-usw4a0-tun99");
  assert.equal(tun[0].model, "G4");
  assert.equal(tun[0].proxyToken, "tok_tun_xyz");
  assert.equal(tun[0].proxyUrl, "https://8080-gpu-g4-s-ut-usw4a0-tun99-a.us-west4.prod.r.colab.dev");
});

test("validateAssignment distinguishes retryable missing proxy metadata from hardware mismatch", () => {
  const { agent } = loadAgent();
  const t = agent._test;
  const g4NoProxy = {
    managedId: "gpu-g4-s-noproxy",
    model: "G4",
    shape: "high_ram",
    proxyUrl: "",
    proxyToken: "",
  };
  const missing = t.validateAssignment(g4NoProxy, "G4", "high_ram", 0, ["G4"], Date.now());
  assert.equal(missing.ok, false);
  assert.equal(missing.retryable, true);
  assert.notEqual(missing.mismatch, true);

  const wrongGpu = t.validateAssignment(
    {
      managedId: "gpu-a100-hm-sub",
      model: "A100",
      shape: "high_ram",
      proxyUrl: "https://8080-gpu-a100-hm-sub.prod.r.colab.dev",
      proxyToken: "tok",
    },
    "G4",
    "high_ram",
    0,
    ["G4"],
    Date.now(),
  );
  assert.equal(wrongGpu.ok, false);
  assert.equal(wrongGpu.mismatch, true);
});

test("connState treats Reconnect G4 with hidden Disk nodes and stale connectState as disconnected", () => {
  const source = fs.readFileSync(path.join(__dirname, "colab-page-agent.js"), "utf8");
  function FakeXHR() {}
  FakeXHR.prototype.open = function () {};
  FakeXHR.prototype.send = function () {};
  const visibleNode = {
    nodeType: 1,
    tagName: "SPAN",
    hidden: false,
    _style: { display: "inline", visibility: "visible", opacity: "1" },
    hasAttribute: () => false,
    getAttribute: () => "",
    childNodes: [{ nodeType: 3, textContent: "重新连接 G4 高 RAM" }],
  };
  const hiddenDiskNode = {
    nodeType: 1,
    tagName: "DIV",
    hidden: true,
    _style: { display: "none", visibility: "hidden", opacity: "0" },
    hasAttribute: (k) => k === "hidden",
    getAttribute: () => "",
    childNodes: [{ nodeType: 3, textContent: "RAM 磁盘" }],
  };
  const fakeBtn = {
    nodeType: 1,
    tagName: "COLAB-CONNECT-BUTTON",
    connectState: "connected", // stale property after upstream disconnect
    hidden: false,
    _style: { display: "flex", visibility: "visible", opacity: "1" },
    hasAttribute: () => false,
    getAttribute: () => "",
    querySelectorAll: () => [],
    childNodes: [visibleNode, hiddenDiskNode],
  };
  const sandbox = {
    console,
    setTimeout,
    clearTimeout,
    TextEncoder,
    URL,
    crypto: globalThis.crypto,
    innerHeight: 900,
    innerWidth: 1440,
    XMLHttpRequest: FakeXHR,
    getComputedStyle: (el) => (el && el._style) || { display: "block", visibility: "visible", opacity: "1" },
    location: {
      href: "https://colab.research.google.com/notebooks/empty.ipynb?authuser=2",
      origin: "https://colab.research.google.com",
    },
    document: {
      readyState: "complete",
      cookie: "SAPISID=test_sapisid",
      addEventListener: () => {},
      querySelector: (sel) => (sel === "colab-connect-button" ? fakeBtn : null),
      dispatchEvent: () => {},
    },
    window: {
      addEventListener: () => {},
      removeEventListener: () => {},
      postMessage: () => {},
      __colabhiveSend: () => {},
    },
  };
  sandbox.window.crypto = sandbox.crypto;
  vm.runInNewContext(source, sandbox, { filename: "colab-page-agent.js" });
  assert.equal(sandbox.window.__colabhiveAgent._test.connState(), "disconnected");
});
