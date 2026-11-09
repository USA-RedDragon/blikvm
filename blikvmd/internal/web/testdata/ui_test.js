"use strict";

// Tests of page state in ui/app.js, ui/audio.js and ui/settings.js, run
// in the stand-in browser of uiharness.js.
// Run with: node --test internal/web/testdata/ui_test.js

const test = require("node:test");
const assert = require("node:assert");
const { load, el } = require("./uiharness.js");

const tick = () => new Promise((r) => setImmediate(r));

function sockets() {
  const all = [];
  function WebSocket(url) {
    const s = el("ws");
    s.url = url;
    s.readyState = 1;
    s.sent = [];
    s.send = (m) => s.sent.push(m);
    all.push(s);
    return s;
  }
  WebSocket.OPEN = 1;
  return { WebSocket, all };
}

// hidSocket installs a status socket that records what the page sends.
function hidSocket(ev) {
  ev("globalThis.__sent = []; ws = { readyState: 1, send: (m) => globalThis.__sent.push(JSON.parse(m)) }");
}

test("logging out stops the audio", () => {
  const ev = load();
  ev("blikvmdAudio.on = true; stopAll();");
  assert.strictEqual(ev("blikvmdAudio.on"), false);
});

test("the audio socket backs off when it keeps closing", () => {
  const delays = [];
  const { WebSocket, all } = sockets();
  const ev = load({ WebSocket, AudioWorkletNode: el("AudioWorkletNode"), setTimeout: (f, d) => { delays.push(d); return 1; } });
  ev("blikvmdAudio.on = true; blikvmdAudio.ctx = {}; blikvmdAudio.transport = 'ws';");
  for (let i = 0; i < 3; i++) {
    ev("blikvmdAudio.startWS()");
    all[all.length - 1].onclose();
  }
  assert.deepStrictEqual(delays, [1000, 2000, 4000]);
});

test("an audio hello for a replaced socket does nothing", async () => {
  const ev = load({ AudioDecoder: Object.assign(function () { return el("dec"); }, { isConfigSupported: async () => ({ supported: true }) }) });
  const sock = { sent: [], send(m) { this.sent.push(m); } };
  ev("blikvmdAudio.ws = {}");
  const ctx = ev("blikvmdAudio");
  await ctx.hello({ formats: ["opus", "pcm"], rate: 48000, channels: 2 }, sock);
  assert.deepStrictEqual(sock.sent, []);
});

test("two audio starts make one AudioContext", async () => {
  let made = 0;
  function AudioContext() {
    made++;
    return { state: "running", destination: {}, audioWorklet: { addModule: () => tick() }, createGain: () => ({ gain: {}, connect() {} }) };
  }
  const ev = load({ AudioContext });
  const a = ev("blikvmdAudio");
  await Promise.all([a.ensureContext(), a.ensureContext()]);
  assert.strictEqual(made, 1);
});

test("a stream that never reached the board does not mark its transport failed", async () => {
  const ev = load();
  ev(`videoChoice.kind = () => "webcodecs";
      SOURCES.webcodecs.start = () => Promise.reject(new Error("network down"));
      player.start();`);
  await tick();
  assert.strictEqual(ev("videoChoice.recentFail('webcodecs')"), false);
  ev(`SOURCES.webcodecs.start = (signal, onFrame, st) => { st.hello = true; return Promise.reject(new Error("no decoder")); };
      player.start();`);
  await tick();
  assert.strictEqual(ev("videoChoice.recentFail('webcodecs')"), true);
});

test("the video socket marks the stream when the board answers", () => {
  const { WebSocket, all } = sockets();
  const ev = load({ WebSocket });
  const st = {};
  ev("globalThis.__h264Socket = h264Socket");
  ev("__h264Socket")(new AbortController().signal, { text() {}, binary() {}, close() {} }, st);
  all[0].onmessage({ data: JSON.stringify({ t: "hello", presets: {}, preset: "default" }) });
  assert.strictEqual(st.hello, true);
});

test("a probe works when the resource timing buffer is full", async () => {
  const entries = [];
  const perf = {
    timeOrigin: 0, now: () => 0,
    getEntriesByName: (n) => entries.filter((e) => e.name === n),
    clearResourceTimings: () => { entries.length = 0; },
  };
  const add = (name) => { if (entries.length < 250) entries.push({ name, responseStart: 1, responseEnd: 11 }); };
  const fetch = async (url) => ({
    ok: true, headers: { get: () => "20000" },
    arrayBuffer: async () => { add(new URL(url, "https://kvm/").href); return new ArrayBuffer(20000); },
  });
  const ev = load({ performance: perf, fetch });
  for (let i = 0; i < 250; i++) add("https://kvm/api/session?" + i);
  const vc = ev("videoChoice");
  await vc.probe({ minRate: 1e6 });
  assert.strictEqual(vc.probeRate, 16e6);
});

test("a drag released outside the screen releases the button", () => {
  const ev = load();
  hidSocket(ev);
  const screen = ev("screenEl");
  screen.contains = (x) => x === screen;
  screen.dispatch("mousedown", { buttons: 1, clientX: 10, clientY: 10, preventDefault() {} });
  ev("dispatchWindow")("mouseup", { target: el("toolbar"), buttons: 0 });
  const sent = ev("__sent");
  assert.strictEqual(JSON.stringify(sent[sent.length - 1]), JSON.stringify({ t: "b", b: 0 }));
});

test("macOS: releasing Command releases the keys pressed with it", () => {
  const ev = load({ navigator: { userAgent: "node", platform: "MacIntel" } });
  hidSocket(ev);
  const screen = ev("screenEl");
  const key = (type, code) => screen.dispatch(type, { code, repeat: false, preventDefault() {} });
  key("keydown", "ShiftLeft");
  key("keydown", "MetaLeft");
  key("keydown", "KeyC");
  key("keyup", "MetaLeft");
  const ups = ev("__sent").filter((m) => m.t === "k" && !m.d).map((m) => m.c);
  assert.strictEqual(ups.join(" "), "MetaLeft KeyC");
});

test("the video menu does not rewrite unchanged labels", () => {
  const ev = load();
  let writes = 0;
  const opt = () => {
    let t = "";
    return { get textContent() { return t; }, set textContent(v) { writes++; t = v; } };
  };
  const sel = ev("$('video-mode')");
  sel.options = [opt(), opt(), opt()];
  ev("videoChoice.menu(); videoChoice.menu(); videoChoice.menu();");
  assert.strictEqual(writes, 2);
});

test("an incremental JPEG decoder is closed after the frame", async () => {
  let closed = 0;
  function ImageDecoder() {
    return { decode: async () => ({ image: {} }), close: () => { closed++; } };
  }
  const ev = load({ ImageDecoder });
  const sink = ev("frameSink")("incremental");
  sink.push(new Uint8Array(4));
  await sink.end();
  await tick();
  assert.strictEqual(closed, 1);
});

test("a pending network change opens Settings once, not at every refresh", async () => {
  const intervals = [];
  let page = null;
  const pending = { deadline: new Date(Date.now() + 60000).toISOString(), next: { mode: "dhcp" }, previous: {} };
  const fetch = (url) => url !== "/api/settings" ? new Promise(() => {}) :
    Promise.resolve({ status: 200, ok: true, json: async () => ({ settings: { ssh: {} }, pending }) });
  const document = el("document");
  document.createElement = (tag) => {
    const e = el(tag);
    e.setAttribute = (k, v) => { if (k === "id" && v === "settings") page = e; };
    return e;
  };
  const ev = load({ fetch, document, setInterval: (f, d) => { intervals.push([f, d]); return 1; } });
  ev("loggedIn = true; $('app').hidden = false;");
  const refresh = intervals.filter(([, d]) => d === 15000).pop()[0];
  const settle = async () => { for (let i = 0; i < 10; i++) await tick(); };
  refresh();
  await settle();
  assert.strictEqual(page.hidden, false);
  page.hidden = true;
  refresh();
  await settle();
  assert.strictEqual(page.hidden, true);
});
