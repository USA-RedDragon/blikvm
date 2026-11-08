"use strict";

const $ = (id) => document.getElementById(id);
let csrf = "";
let ws = null;
let wsRetry = 0;
let status = null;
let relMode = false;

async function api(method, path, body) {
  const opt = { method, headers: {}, credentials: "same-origin" };
  if (method !== "GET") opt.headers["X-CSRF-Token"] = csrf;
  if (body !== undefined) {
    opt.headers["Content-Type"] = "application/json";
    opt.body = JSON.stringify(body);
  }
  const r = await fetch(path, opt);
  let data = null;
  try { data = await r.json(); } catch (_) { data = null; }
  if (r.status === 503 && data && data.setup) {
    checkSetup();
    throw new Error("setup required");
  }
  if (r.status === 401 && path !== "/api/login") {
    showLogin();
    throw new Error("login required");
  }
  if (!r.ok) throw new Error((data && data.error) || r.statusText);
  return data;
}

function showLogin() {
  stopAll();
  $("app").hidden = true;
  $("setup").hidden = true;
  $("login").hidden = false;
  $("login-pass").value = "";
  $("login-pass").focus();
}

function showApp() {
  $("login").hidden = true;
  $("setup").hidden = true;
  $("app").hidden = false;
  startVideo();
  connectWS();
  $("screen").focus();
}

function stopAll() {
  stopVideo();
  clearTimeout(wsTimer);
  if (ws) { ws.onclose = null; ws.close(); ws = null; }
  setConnState(true);
}

$("login-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  $("login-error").textContent = "";
  try {
    const d = await api("POST", "/api/login", { user: $("login-user").value, password: $("login-pass").value });
    csrf = d.csrf;
    showApp();
  } catch (err) {
    $("login-error").textContent = err.message;
  }
});

$("btn-logout").addEventListener("click", async () => {
  try { await api("POST", "/api/logout"); } catch (_) { /* ignore */ }
  csrf = "";
  showLogin();
});

/* Video */

// The video path has three parts:
//  - a source reads the stream and hands encoded frames to the player as
//    { decode: () => Promise<ImageBitmap|VideoFrame>, capMs } (capMs is the
//    board's capture time in Unix ms, or null). mjpegSource is the only one
//    today; a WebCodecs H.264 source can implement the same start(signal, onFrame).
//  - the renderer decodes the newest frame, draws it on the canvas and
//    records the capture-to-display latency.
//  - the player starts the source, watches for stalls and reconnects with backoff.

const video = $("video");
const vctx = video.getContext("2d");
const latSamples = [];
const clock = { samples: [], offset: null, rtt: null };

function indexOf(buf, len, pat, from) {
  outer: for (let i = from; i + pat.length <= len; i++) {
    for (let j = 0; j < pat.length; j++) if (buf[i + j] !== pat[j]) continue outer;
    return i;
  }
  return -1;
}

const CRLF2 = [13, 10, 13, 10];

// decodeMode is "incremental" when the browser has ImageDecoder (WebCodecs):
// each JPEG is fed to the decoder while it downloads, so decoding overlaps
// the transfer and ends about 2 ms after the last byte instead of 10 to 15.
// Other browsers decode the whole JPEG with createImageBitmap.
let decodeMode = null;

async function pickDecodeMode() {
  if (decodeMode) return decodeMode;
  decodeMode = "whole";
  if (new URLSearchParams(location.search).get("decode") === "whole") return decodeMode;
  try {
    if (typeof ImageDecoder !== "undefined" && typeof ReadableStream !== "undefined" &&
        await ImageDecoder.isTypeSupported("image/jpeg")) decodeMode = "incremental";
  } catch (_) { /* keep whole-frame decoding */ }
  return decodeMode;
}

function frameSink(mode) {
  if (mode === "incremental") {
    let ctrl;
    const data = new ReadableStream({ start(c) { ctrl = c; } });
    const dec = new ImageDecoder({ type: "image/jpeg", data });
    const result = dec.decode().then((r) => r.image);
    result.catch(() => {});
    return {
      push(piece) { ctrl.enqueue(piece); },
      end() { ctrl.close(); return result; },
      cancel() { try { ctrl.error(new Error("cancelled")); } catch (_) { /* closed */ } dec.close(); },
    };
  }
  const parts = [];
  return {
    push(piece) { parts.push(piece); },
    end() { return createImageBitmap(new Blob(parts, { type: "image/jpeg" })); },
    cancel() {},
  };
}

const mjpegSource = {
  name: "mjpeg",
  async start(signal, onFrame) {
    const mode = await pickDecodeMode();
    const r = await fetch("/api/stream.mjpeg", { credentials: "same-origin", cache: "no-store", signal });
    if (r.status === 401) { showLogin(); return; }
    if (!r.ok || !r.body) throw new Error(r.statusText || "HTTP " + r.status);
    const reader = r.body.getReader();
    let buf = new Uint8Array(64 << 10);
    let len = 0;
    let cur = null;
    signal.addEventListener("abort", () => { if (cur) cur.sink.cancel(); });
    for (;;) {
      const { value, done } = await reader.read();
      const chunkAt = performance.now();
      if (done) throw new Error("stream ended");
      if (len + value.length > buf.length) {
        const n = new Uint8Array(Math.max(buf.length * 2, len + value.length));
        n.set(buf.subarray(0, len));
        buf = n;
      }
      buf.set(value, len);
      len += value.length;
      let off = 0;
      for (;;) {
        if (!cur) {
          const h = indexOf(buf, len, CRLF2, off);
          if (h < 0) break;
          const head = new TextDecoder().decode(buf.subarray(off, h));
          const m = /Content-Length:\s*(\d+)/i.exec(head);
          if (!m) throw new Error("bad part");
          const us = (name) => {
            const x = new RegExp(name + ":\\s*(\\d+)", "i").exec(head);
            return x ? parseInt(x[1], 10) / 1000 : null;
          };
          cur = {
            size: parseInt(m[1], 10), got: 0, sink: frameSink(mode),
            capMs: us("X-Capture-Time"),
            t: { deq: us("X-Dequeue-Time"), send: us("X-Send-Time"), first: chunkAt, size: 0, mode },
          };
          cur.t.size = cur.size;
          off = h + 4;
        }
        const take = Math.min(cur.size - cur.got, len - off);
        if (take > 0) {
          cur.sink.push(buf.slice(off, off + take));
          off += take;
          cur.got += take;
        }
        if (cur.got < cur.size) break;
        const f = cur;
        cur = null;
        f.t.last = chunkAt;
        f.t.decStart = mode === "incremental" ? f.t.first : chunkAt;
        onFrame({ result: f.sink.end(), cancel: () => f.sink.cancel(), capMs: f.capMs, t: f.t });
      }
      if (off > 0) {
        buf.copyWithin(0, off, len);
        len -= off;
      }
    }
  },
};

// The renderer decodes frames in parallel and draws only a frame newer than
// the one on the canvas, so a slow decode never holds back the next frame.
const MAX_INFLIGHT = 3;

const renderer = {
  seq: 0,
  drawn: 0,
  inflight: [],
  skipped: 0,
  push(f) {
    f.seq = ++this.seq;
    this.inflight.push(f);
    while (this.inflight.length > MAX_INFLIGHT) {
      const old = this.inflight.shift();
      old.cancel();
      this.skipped++;
    }
    f.result.then((img) => this.present(f, img), () => this.done(f));
  },
  done(f) {
    const i = this.inflight.indexOf(f);
    if (i >= 0) this.inflight.splice(i, 1);
  },
  present(f, img) {
    const decEnd = performance.now();
    this.done(f);
    if (f.seq <= this.drawn) {
      img.close();
      this.skipped++;
      return;
    }
    this.drawn = f.seq;
    const w = img.displayWidth || img.width;
    const h = img.displayHeight || img.height;
    if (video.width !== w || video.height !== h) {
      video.width = w;
      video.height = h;
    }
    vctx.drawImage(img, 0, 0);
    img.close();
    const drawn = performance.now();
    player.shown();
    if (f.capMs === null) return;
    requestAnimationFrame(() => {
      // The first rAF callback runs before the frame that contains the
      // canvas update is composited; the second one is when it is shown.
      requestAnimationFrame((ts) => {
        if (clock.offset === null) return;
        const b = (t) => performance.timeOrigin + t + clock.offset;
        const t = f.t;
        const decFrom = Math.max(t.decStart, t.last);
        latSamples.push({
          at: performance.now(),
          ms: b(ts) - f.capMs,
          device: t.deq !== null ? t.deq - f.capMs : null,
          server: t.send !== null && t.deq !== null ? t.send - t.deq : null,
          network: t.send !== null ? b(t.last) - t.send : null,
          transfer: t.last - t.first,
          queue: Math.max(0, t.decStart - t.last),
          decode: decEnd - decFrom,
          draw: drawn - decEnd,
          display: ts - drawn,
          size: t.size,
          mode: t.mode,
        });
      });
    });
  },
  clear() {
    for (const f of this.inflight) f.cancel();
    this.inflight = [];
  },
};

// STALL_MS must stay well above the server's keepalive (one frame a second
// even when the picture does not change).
const STALL_MS = 5000;

const player = {
  source: mjpegSource,
  abort: null,
  timer: null,
  lastFrame: 0,
  delay: 1000,
  running: false,
  msg(text) {
    $("video-msg").textContent = text;
    $("video-msg").hidden = !text;
  },
  start(text) {
    this.stop();
    this.running = true;
    this.msg(text || "Connecting...");
    const ctl = new AbortController();
    this.abort = ctl;
    this.lastFrame = performance.now();
    this.source.start(ctl.signal, (f) => renderer.push(f)).catch(() => {}).finally(() => {
      if (this.abort !== ctl || ctl.signal.aborted) return;
      this.retry("No video.");
    });
  },
  stop() {
    this.running = false;
    clearTimeout(this.timer);
    if (this.abort) { this.abort.abort(); this.abort = null; }
    renderer.clear();
  },
  retry(why) {
    const d = this.delay;
    this.stop();
    this.delay = Math.min(this.delay * 2, 15000);
    if ($("app").hidden || document.hidden) return;
    this.msg(`${why} Reconnecting in ${Math.round(d / 1000)} s...`);
    this.timer = setTimeout(() => this.start("Reconnecting..."), d);
  },
  shown() {
    this.lastFrame = performance.now();
    this.delay = 1000;
    if (!$("video-msg").hidden) this.msg("");
  },
  watch() {
    if (this.running && this.abort && performance.now() - this.lastFrame > STALL_MS) {
      this.retry("Video stalled.");
    }
  },
};

setInterval(() => player.watch(), 1000);

function startVideo() { player.start(); }
function stopVideo() { player.stop(); }

const STAGES = [
  ["device", "capture to read on the board"],
  ["server", "read to sent"],
  ["network", "sent to last byte here"],
  ["transfer", "first to last byte here"],
  ["queue", "waiting for the decoder"],
  ["decode", "JPEG decode after the last byte"],
  ["draw", "draw on the canvas"],
  ["display", "draw to shown"],
];

function median(v) {
  const s = v.filter((x) => x !== null && x !== undefined && isFinite(x)).sort((a, b) => a - b);
  return s.length ? s[Math.floor(s.length / 2)] : null;
}

function latencyWindow() {
  const cut = performance.now() - 1000;
  while (latSamples.length && latSamples[0].at < cut) latSamples.shift();
  return latSamples;
}

function latencyMedian() {
  const w = latencyWindow();
  return w.length ? median(w.map((s) => s.ms)) : null;
}

function latencyBreakdown() {
  const w = latencyWindow();
  if (!w.length) return null;
  const out = { total: median(w.map((s) => s.ms)), frames: w.length, kb: median(w.map((s) => s.size)) / 1024 };
  for (const [k] of STAGES) out[k] = median(w.map((s) => s[k]));
  return out;
}

function clockPing() {
  if (!ws || ws.readyState !== WebSocket.OPEN) return;
  const id = (clockPing.id = ((clockPing.id || 0) + 1) >>> 0);
  clock.sent = clock.sent || new Map();
  clock.sent.set(id, performance.timeOrigin + performance.now());
  send({ t: "ping", id });
}

function clockPong(m) {
  if (!clock.sent || !clock.sent.has(m.id)) return;
  const t0 = clock.sent.get(m.id);
  clock.sent.delete(m.id);
  const t1 = performance.timeOrigin + performance.now();
  const rtt = t1 - t0;
  clock.samples.push({ rtt, offset: m.server_us / 1000 - (t0 + t1) / 2 });
  if (clock.samples.length > 15) clock.samples.shift();
  const best = clock.samples.reduce((a, b) => (b.rtt < a.rtt ? b : a));
  clock.offset = best.offset;
  clock.rtt = rtt;
}

setInterval(clockPing, 2000);

let lastLatency = null;
const latDebug = new URLSearchParams(location.search).has("debug");

function fmtMs(v) { return v === null || v === undefined ? "?" : `${v.toFixed(1)} ms`; }

function showLatency() {
  const el = $("chip-latency");
  const br = latencyBreakdown();
  if (br) lastLatency = br;
  const l = lastLatency;
  el.textContent = l === null || l.total === null ? "-- ms" : `${Math.max(0, Math.round(l.total))} ms`;
  const lines = ["Capture to display, median over 1 s" + (!br && l ? " (no new frames; last value)" : "")];
  if (l) {
    for (const [k, label] of STAGES) lines.push(`${label}: ${fmtMs(l[k])}`);
    lines.push(`frames in the last second: ${l.frames}, median size ${l.kb ? l.kb.toFixed(0) : "?"} KB, skipped by the renderer: ${renderer.skipped}`);
    lines.push(`decoding: ${decodeMode === "incremental" ? "incremental (ImageDecoder, overlaps the download)" : "whole frame (createImageBitmap)"}`);
  }
  lines.push(clock.rtt !== null ? `network round trip: ${Math.round(clock.rtt)} ms` : "waiting for clock sync");
  el.title = lines.join("\n");
  if (latDebug) {
    const box = $("lat-debug");
    box.hidden = false;
    box.textContent = lines.join("\n");
  }
}

setInterval(showLatency, 500);

document.addEventListener("visibilitychange", () => {
  if ($("app").hidden) return;
  if (document.hidden) {
    stopVideo();
    releaseAll();
  } else {
    startVideo();
  }
});

/* WebSocket */

// The server sends a status message every second. If nothing arrives for
// WS_DEAD_MS the socket is treated as dead (a silent network drop can leave
// it half open for minutes), closed and opened again.
const WS_DEAD_MS = 5000;
let wsLast = 0;
let wsTimer = null;

function setConnState(up) {
  const el = $("chip-conn");
  el.hidden = up;
  el.textContent = "Disconnected, reconnecting...";
}

function connectWS() {
  if (ws) return;
  clearTimeout(wsTimer);
  const u = (location.protocol === "https:" ? "wss://" : "ws://") + location.host + "/api/ws?csrf=" + encodeURIComponent(csrf);
  const sock = new WebSocket(u);
  ws = sock;
  wsLast = performance.now();
  sock.onopen = () => {
    wsRetry = 0;
    wsLast = performance.now();
    setConnState(true);
    clock.samples = [];
    send({ t: "release" });
    for (let i = 0; i < 3; i++) setTimeout(clockPing, i * 150);
  };
  sock.onmessage = (ev) => {
    wsLast = performance.now();
    let m;
    try { m = JSON.parse(ev.data); } catch (_) { return; }
    if (m.t === "status") applyStatus(m.status);
    if (m.t === "leds") applyLEDs(m.leds);
    if (m.t === "pong") clockPong(m);
  };
  sock.onclose = () => wsDown(sock);
}

function wsDown(sock) {
  if (ws !== sock) return;
  sock.onopen = sock.onmessage = sock.onclose = null;
  try { sock.close(); } catch (_) { /* already closed */ }
  ws = null;
  pressed.clear();
  buttons = 0;
  if ($("app").hidden) return;
  setConnState(false);
  scheduleWS();
}

function scheduleWS() {
  wsRetry = Math.min(wsRetry + 1, 5);
  clearTimeout(wsTimer);
  wsTimer = setTimeout(async () => {
    try {
      const s = await api("GET", "/api/session");
      csrf = s.csrf;
      connectWS();
    } catch (_) {
      if (!$("app").hidden && !ws) scheduleWS();
    }
  }, 1000 * wsRetry);
}

setInterval(() => {
  if (ws && performance.now() - wsLast > WS_DEAD_MS) wsDown(ws);
}, 1000);

function send(m) {
  if (ws && ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify(m));
}

/* Status */

function chip(id, on, bad) {
  const el = $(id);
  el.classList.toggle("on", !!on);
  el.classList.toggle("bad", !!bad);
}

function applyLEDs(l) {
  chip("chip-num", l.num);
  chip("chip-caps", l.caps);
  chip("chip-scroll", l.scroll);
}

function fmtBytes(n) {
  if (!n && n !== 0) return "?";
  const u = ["B", "KiB", "MiB", "GiB", "TiB"];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return (i ? n.toFixed(1) : n) + " " + u[i];
}

function applyStatus(s) {
  status = s;
  const usb = s.hid.enabled ? (s.hid.usb || "?") : "off";
  $("chip-usb").textContent = "USB " + usb;
  chip("chip-usb", usb === "configured", usb !== "configured");
  applyLEDs(s.hid.leds || {});
  $("btn-rel").hidden = !s.hid.relative;
  if (s.atx) {
    chip("chip-power", s.atx.power_led);
    chip("chip-hdd", s.atx.hdd_led);
    $("atx-power").textContent = s.atx.power_led ? "on" : "off";
    $("atx-hdd").textContent = s.atx.hdd_led ? "on" : "off";
    $("atx-mode").textContent = "Mode: " + s.atx.mode + (s.atx.busy ? " (pressing...)" : "") + (s.atx.error ? " - " + s.atx.error : "");
  } else {
    $("atx-mode").textContent = "ATX control is disabled.";
  }
  $("chip-power").hidden = $("chip-hdd").hidden = !s.atx;
  const v = s.video || {};
  const st = v.stats || {};
  $("chip-video").textContent = v.enabled ? (st.running ? `${st.sent_fps.toFixed(0)} fps` : "video idle") : "video off";
  chip("chip-video", false, v.enabled && st.error);
  if (st.error) $("chip-video").title = st.error;
  $("paste-state").textContent = s.hid.pasting ? "typing..." : "";
  if (s.msd) {
    const a = s.msd.attached;
    $("media-attached").textContent = a ? `Attached: ${a.name} as ${a.mode === "cdrom" ? "CD-ROM" : "disk"}${a.read_only ? " (read-only)" : ""}` : "Nothing attached.";
    $("media-eject").disabled = !a;
    if (!$("panel-media").hidden && JSON.stringify(a) !== lastAttached) refreshMedia();
  }
  renderInfo(s);
}

let lastAttached = "";

function renderInfo(s) {
  const sys = s.sys || {};
  const v = s.video || {};
  const st = v.stats || {};
  const rows = [
    ["Host", sys.hostname],
    ["Addresses", (sys.ips || []).join(", ")],
    ["CPU temperature", sys.has_temp ? sys.temp_c.toFixed(1) + " °C" : "n/a"],
    ["Uptime", s.uptime],
    ["Load", sys.load1],
    ["Memory used", sys.mem_total ? `${fmtBytes(sys.mem_total - sys.mem_available)} of ${fmtBytes(sys.mem_total)}` : "?"],
    ["Video", v.enabled ? `${v.width}x${v.height}, captured at ${v.capture_fps || "?"} fps, sent at ${v.fps ? "up to " + v.fps + " fps" : "the link's rate"}` : "disabled"],
    ["Viewers", st.viewers],
    ["Captured fps", st.running ? st.captured_fps.toFixed(1) : "idle"],
    ["Sent fps", st.running ? st.sent_fps.toFixed(1) : "idle"],
    ["Avg frame", fmtBytes(st.avg_frame_size)],
    ["Max frame", fmtBytes(st.max_frame_size)],
    ["Same frames dropped", st.dropped_same],
    ["Capture to read", st.running && st.device_ms !== undefined ? st.device_ms.toFixed(1) + " ms" : "idle"],
    ["Stale frames skipped", st.stale_skipped],
    ["Video error", st.error || "none"],
    ["USB", s.hid.enabled ? s.hid.usb : "disabled"],
    ["Version", s.version],
  ];
  const dl = $("info-list");
  dl.replaceChildren();
  for (const [k, val] of rows) {
    const dt = document.createElement("dt");
    dt.textContent = k;
    const dd = document.createElement("dd");
    dd.textContent = val === undefined || val === null ? "?" : String(val);
    dl.append(dt, dd);
  }
}

/* Panels */

for (const b of document.querySelectorAll("[data-panel]")) {
  b.addEventListener("click", () => {
    const name = b.dataset.panel;
    for (const p of document.querySelectorAll(".panel")) {
      const show = p.id === "panel-" + name && p.hidden;
      p.hidden = !show;
    }
    for (const o of document.querySelectorAll("[data-panel]")) {
      o.classList.toggle("active", !$("panel-" + o.dataset.panel).hidden);
    }
    if (name === "media" && !$("panel-media").hidden) refreshMedia();
  });
}

function confirmDialog(text) {
  return new Promise((resolve) => {
    const d = $("confirm");
    $("confirm-text").textContent = text;
    d.returnValue = "";
    d.addEventListener("close", () => resolve(d.returnValue === "ok"), { once: true });
    d.showModal();
  });
}

/* Keyboard */

const screenEl = $("screen");
const pressed = new Set();

screenEl.addEventListener("keydown", (e) => {
  e.preventDefault();
  if (e.repeat) return;
  pressed.add(e.code);
  send({ t: "k", c: e.code, d: true });
});

screenEl.addEventListener("keyup", (e) => {
  e.preventDefault();
  pressed.delete(e.code);
  send({ t: "k", c: e.code, d: false });
});

function releaseAll() {
  pressed.clear();
  buttons = 0;
  send({ t: "release" });
}

screenEl.addEventListener("blur", releaseAll);
window.addEventListener("blur", releaseAll);

$("btn-release").addEventListener("click", async () => {
  releaseAll();
  try { await api("POST", "/api/hid/release"); } catch (_) { /* ignore */ }
  screenEl.focus();
});

$("btn-cad").addEventListener("click", () => {
  for (const c of ["ControlLeft", "AltLeft", "Delete"]) send({ t: "k", c, d: true });
  setTimeout(() => {
    for (const c of ["Delete", "AltLeft", "ControlLeft"]) send({ t: "k", c, d: false });
  }, 100);
  screenEl.focus();
});

/* Mouse */

let buttons = 0;
let pendingMove = null;
let relAcc = { dx: 0, dy: 0 };
let frameQueued = false;
let wheelAcc = { y: 0, x: 0 };

function flush() {
  frameQueued = false;
  if (pendingMove) {
    send({ t: "m", x: pendingMove.x, y: pendingMove.y });
    pendingMove = null;
  }
  if (relAcc.dx || relAcc.dy) {
    send({ t: "r", dx: relAcc.dx, dy: relAcc.dy, b: buttons });
    relAcc = { dx: 0, dy: 0 };
  }
}

function queue() {
  if (!frameQueued) {
    frameQueued = true;
    requestAnimationFrame(flush);
  }
}

function absPos(e) {
  const r = video.getBoundingClientRect();
  const nw = video.width > 300 ? video.width : (status && status.video.width) || 1920;
  const nh = video.height > 150 ? video.height : (status && status.video.height) || 1080;
  const scale = Math.min(r.width / nw, r.height / nh);
  const w = nw * scale;
  const h = nh * scale;
  const x = (e.clientX - r.left - (r.width - w) / 2) / w;
  const y = (e.clientY - r.top - (r.height - h) / 2) / h;
  const c = (v) => Math.max(0, Math.min(32767, Math.round(v * 32767)));
  return { x: c(x), y: c(y) };
}

screenEl.addEventListener("mousemove", (e) => {
  if (relMode) {
    if (document.pointerLockElement !== screenEl) return;
    relAcc.dx += e.movementX;
    relAcc.dy += e.movementY;
  } else {
    pendingMove = absPos(e);
  }
  queue();
});

function sendButtons(e) {
  buttons = e.buttons & 0x1f;
  flush();
  if (relMode) send({ t: "r", dx: 0, dy: 0, b: buttons });
  else {
    send({ t: "m", ...absPos(e) });
    send({ t: "b", b: buttons });
  }
}

screenEl.addEventListener("mousedown", (e) => {
  e.preventDefault();
  screenEl.focus();
  if (relMode && document.pointerLockElement !== screenEl) {
    screenEl.requestPointerLock();
    return;
  }
  sendButtons(e);
});
screenEl.addEventListener("mouseup", (e) => { e.preventDefault(); sendButtons(e); });
screenEl.addEventListener("contextmenu", (e) => e.preventDefault());

screenEl.addEventListener("wheel", (e) => {
  e.preventDefault();
  const unit = e.deltaMode === 1 ? 1 : e.deltaMode === 2 ? 3 : 1 / 60;
  wheelAcc.y += e.deltaY * unit;
  wheelAcc.x += e.deltaX * unit;
  const dy = Math.trunc(wheelAcc.y);
  const dx = Math.trunc(wheelAcc.x);
  if (dy || dx) {
    wheelAcc.y -= dy;
    wheelAcc.x -= dx;
    send({ t: "w", dy: -Math.max(-8, Math.min(8, dy)), dx: Math.max(-8, Math.min(8, dx)) });
  }
}, { passive: false });

$("btn-rel").addEventListener("click", () => {
  relMode = !relMode;
  $("btn-rel").classList.toggle("active", relMode);
  screenEl.classList.toggle("nocursor", relMode);
  if (!relMode && document.pointerLockElement) document.exitPointerLock();
  screenEl.focus();
});

/* Fullscreen */

$("btn-full").addEventListener("click", async () => {
  if (document.fullscreenElement) {
    await document.exitFullscreen();
    return;
  }
  await screenEl.requestFullscreen();
  if (navigator.keyboard && navigator.keyboard.lock) {
    try { await navigator.keyboard.lock(); } catch (_) { /* not supported */ }
  }
  screenEl.focus();
});

/* Paste */

$("paste-go").addEventListener("click", async () => {
  const text = $("paste-text").value;
  if (!text) return;
  try {
    const r = await api("POST", "/api/hid/paste", { text });
    $("paste-state").textContent = `typing ${r.chars} characters...`;
  } catch (err) {
    $("paste-state").textContent = err.message;
  }
});

$("paste-cancel").addEventListener("click", async () => {
  try { await api("POST", "/api/hid/paste/cancel"); } catch (_) { /* ignore */ }
});

/* ATX */

const atxText = {
  "power": "Press the power button of the host briefly?",
  "power-long": "Hold the power button for 5 seconds? This forces the host off and may lose data.",
  "reset": "Press the reset button of the host? Unsaved work is lost.",
};

for (const b of document.querySelectorAll("[data-atx]")) {
  b.addEventListener("click", async () => {
    const act = b.dataset.atx;
    $("atx-error").textContent = "";
    if (!(await confirmDialog(atxText[act]))) return;
    try {
      await api("POST", "/api/atx/" + act, { confirm: true });
    } catch (err) {
      $("atx-error").textContent = err.message;
    }
  });
}

/* Media */

function mediaError(msg) { $("media-error").textContent = msg || ""; }

async function refreshMedia() {
  let st;
  try { st = await api("GET", "/api/msd"); } catch (err) { mediaError(err.message); return; }
  lastAttached = JSON.stringify(st.attached);
  const tb = $("media-list");
  tb.replaceChildren();
  if (!st.available) mediaError("Mass storage is not available (USB gadget missing).");
  for (const img of st.images) {
    const tr = document.createElement("tr");
    const name = document.createElement("td");
    name.className = "name";
    name.textContent = img.name;
    const size = document.createElement("td");
    size.textContent = fmtBytes(img.size);
    const act = document.createElement("td");
    act.className = "act";
    const mk = (label, fn, cls) => {
      const b = document.createElement("button");
      b.textContent = label;
      if (cls) b.className = cls;
      b.addEventListener("click", fn);
      act.append(b);
    };
    const attach = async (mode, ro) => {
      mediaError();
      try { await api("POST", "/api/msd/attach", { name: img.name, mode, read_only: ro }); refreshMedia(); } catch (err) { mediaError(err.message); }
    };
    mk("CD-ROM", () => attach("cdrom", true));
    mk("Disk RO", () => attach("disk", true));
    mk("Disk RW", () => attach("disk", false));
    mk("Delete", async () => {
      if (!(await confirmDialog(`Delete ${img.name}?`))) return;
      mediaError();
      try { await api("DELETE", "/api/msd/images/" + encodeURIComponent(img.name)); refreshMedia(); } catch (err) { mediaError(err.message); }
    }, "danger");
    tr.append(name, size, act);
    tb.append(tr);
  }
  $("media-free").textContent = "Free space: " + fmtBytes(st.free);
}

$("media-eject").addEventListener("click", async () => {
  mediaError();
  try { await api("POST", "/api/msd/eject"); refreshMedia(); } catch (err) { mediaError(err.message); }
});

$("media-upload").addEventListener("click", () => {
  const f = $("media-file").files[0];
  if (!f) return;
  mediaError();
  const name = f.name.replace(/[^A-Za-z0-9._+-]/g, "_").replace(/^[^A-Za-z0-9]+/, "").slice(0, 200) || "image.img";
  const xhr = new XMLHttpRequest();
  xhr.open("PUT", "/api/msd/images/" + encodeURIComponent(name));
  xhr.setRequestHeader("X-CSRF-Token", csrf);
  const prog = $("media-progress");
  prog.hidden = false;
  prog.value = 0;
  const started = Date.now();
  xhr.upload.onprogress = (e) => {
    if (!e.lengthComputable) return;
    prog.value = e.loaded / e.total;
    const rate = e.loaded / Math.max(1, (Date.now() - started) / 1000);
    $("media-upload-state").textContent = `${fmtBytes(e.loaded)} of ${fmtBytes(e.total)}, ${fmtBytes(rate)}/s`;
  };
  xhr.onload = () => {
    prog.hidden = true;
    if (xhr.status === 201) {
      $("media-upload-state").textContent = "Uploaded " + name;
    } else {
      let msg = xhr.statusText;
      try { msg = JSON.parse(xhr.responseText).error; } catch (_) { /* keep */ }
      $("media-upload-state").textContent = "";
      mediaError("Upload failed: " + msg);
    }
    refreshMedia();
  };
  xhr.onerror = () => {
    prog.hidden = true;
    mediaError("Upload failed: network error");
  };
  xhr.send(f);
});

/* First-run setup */

let setupMin = 8;

async function checkSetup() {
  const r = await fetch("/api/setup", { credentials: "same-origin", cache: "no-store" });
  if (r.status !== 200) return false;
  const d = await r.json();
  if (!d.required) return false;
  setupMin = d.min_password || 8;
  stopAll();
  $("app").hidden = true;
  $("login").hidden = true;
  $("setup").hidden = false;
  $("setup-code").focus();
  return true;
}

$("setup-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const err = $("setup-error");
  err.textContent = "";
  const pw = $("setup-pass").value;
  if (pw.length < setupMin) { err.textContent = `The password must have at least ${setupMin} characters.`; return; }
  if (pw !== $("setup-pass2").value) { err.textContent = "The passwords do not match."; return; }
  try {
    const r = await fetch("/api/setup", {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ code: $("setup-code").value, user: $("setup-user").value, password: pw, confirm: $("setup-pass2").value }),
    });
    let d = null;
    try { d = await r.json(); } catch (_) { d = null; }
    if (r.status === 201) {
      $("setup-pass").value = $("setup-pass2").value = $("setup-code").value = "";
      $("login-user").value = d.user;
      $("login-note").textContent = "Password set. Log in with it now.";
      showLogin();
      return;
    }
    if (r.status === 404) { showLogin(); return; }
    err.textContent = (d && d.error) || r.statusText;
  } catch (ex) {
    err.textContent = ex.message;
  }
});

/* Start */

(async () => {
  try {
    if (await checkSetup()) return;
  } catch (_) { /* fall through to login */ }
  try {
    const s = await api("GET", "/api/session");
    csrf = s.csrf;
    showApp();
  } catch (_) {
    showLogin();
  }
})();
