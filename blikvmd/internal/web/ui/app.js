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
  $("login").hidden = false;
  $("login-pass").value = "";
  $("login-pass").focus();
}

function showApp() {
  $("login").hidden = true;
  $("app").hidden = false;
  startVideo();
  connectWS();
  $("screen").focus();
}

function stopAll() {
  stopVideo();
  if (ws) { ws.onclose = null; ws.close(); ws = null; }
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

const video = $("video");
let videoTimer = null;

function startVideo() {
  clearTimeout(videoTimer);
  $("video-msg").textContent = "Connecting...";
  $("video-msg").hidden = false;
  video.src = "/api/stream.mjpeg?t=" + Date.now();
}

function stopVideo() {
  clearTimeout(videoTimer);
  video.removeAttribute("src");
}

video.addEventListener("load", () => { $("video-msg").hidden = true; });
video.addEventListener("error", () => {
  if ($("app").hidden || document.hidden) return;
  $("video-msg").textContent = "No video. Retrying...";
  $("video-msg").hidden = false;
  clearTimeout(videoTimer);
  videoTimer = setTimeout(startVideo, 2000);
});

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

function connectWS() {
  if (ws) return;
  const u = (location.protocol === "https:" ? "wss://" : "ws://") + location.host + "/api/ws?csrf=" + encodeURIComponent(csrf);
  ws = new WebSocket(u);
  ws.onopen = () => { wsRetry = 0; };
  ws.onmessage = (ev) => {
    let m;
    try { m = JSON.parse(ev.data); } catch (_) { return; }
    if (m.t === "status") applyStatus(m.status);
    if (m.t === "leds") applyLEDs(m.leds);
  };
  ws.onclose = () => {
    ws = null;
    if ($("app").hidden) return;
    wsRetry = Math.min(wsRetry + 1, 5);
    setTimeout(async () => {
      try {
        const s = await api("GET", "/api/session");
        csrf = s.csrf;
        connectWS();
      } catch (_) { /* showLogin already ran on 401 */ }
    }, 1000 * wsRetry);
  };
}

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
    ["Video", v.enabled ? `${v.width}x${v.height} at ${v.fps} fps` : "disabled"],
    ["Viewers", st.viewers],
    ["Captured fps", st.running ? st.captured_fps.toFixed(1) : "idle"],
    ["Sent fps", st.running ? st.sent_fps.toFixed(1) : "idle"],
    ["Avg frame", fmtBytes(st.avg_frame_size)],
    ["Max frame", fmtBytes(st.max_frame_size)],
    ["Same frames dropped", st.dropped_same],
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
  const nw = video.naturalWidth || (status && status.video.width) || 1920;
  const nh = video.naturalHeight || (status && status.video.height) || 1080;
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

/* Start */

(async () => {
  try {
    const s = await api("GET", "/api/session");
    csrf = s.csrf;
    showApp();
  } catch (_) {
    showLogin();
  }
})();
