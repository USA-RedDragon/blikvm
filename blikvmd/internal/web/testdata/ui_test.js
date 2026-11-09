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
