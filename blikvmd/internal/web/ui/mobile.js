"use strict";

// Touch screens and phone keyboards. Mouse and desktop keyboard input stay
// in app.js; everything here starts from pointer events whose pointerType
// is "touch", or from the hidden text field that opens the phone keyboard.

/* Gestures */

const TAP_MS = 300;
const TAP_SLOP = 10;
const DOUBLE_MS = 300;
const HOLD_MS = 500;
const MULTI_TAP_MS = 400;
const SCROLL_STEP = 24;
const PINCH_SLOP = 16;

// trackpadGain is the pointer speed-up for a finger moving at speed px/ms:
// 1 for slow, careful moves, up to 2.5 for quick flicks.
function trackpadGain(speed) {
  return 1 + 1.5 * Math.max(0, Math.min(1, (speed - 0.1) / 0.9));
}

// makeGestures turns touch points into actions for out(action):
//   {a: "move", dx, dy, dt}  trackpad: the finger moved by dx, dy px in dt ms
//   {a: "point", x, y}       direct touch: put the pointer at client x, y
//   {a: "click", b}          press and release buttons b (1 left, 2 right, 4 middle)
//   {a: "press", b} / {a: "release"}
//   {a: "scroll", dy, dx}    wheel steps, positive is up and right
//   {a: "pinch", k, x, y, dx, dy}  zoom by k around client x, y, moved by dx, dy
//   {a: "pinchEnd"}, {a: "fit"}, {a: "end"} (the last finger lifted)
// opt.mode() is "trackpad" or "direct", opt.zoomed() tells whether the
// picture is zoomed in, opt.timer(fn, ms) and opt.cancel(id) run timers.
function makeGestures(opt) {
  const g = {
    pts: new Map(),
    kind: null,
    max: 0,
    t0: 0,
    lt: 0,
    last: null,
    tapDrag: false,
    hold: 0,
    twoTimer: 0,
    multi: null,
  };
  const out = opt.out;
  const centroid = () => {
    let x = 0, y = 0;
    for (const p of g.pts.values()) { x += p.x; y += p.y; }
    return { x: x / g.pts.size, y: y / g.pts.size };
  };
  const spread = (c) => {
    let d = 0;
    for (const p of g.pts.values()) d += Math.hypot(p.x - c.x, p.y - c.y);
    return Math.max(1, d / g.pts.size);
  };
  const cancelHold = () => {
    if (g.hold) opt.cancel(g.hold);
    g.hold = 0;
  };
  const rebase = () => {
    const m = g.multi;
    m.c = centroid();
    m.s = spread(m.c);
  };
  const startMulti = () => {
    cancelHold();
    const c = centroid();
    g.kind = "multi";
    g.multi = { kind: null, c0: c, c, s0: spread(c), s: spread(c), acc: { x: 0, y: 0 }, far: false };
  };
  const multiMove = () => {
    const m = g.multi;
    if (g.pts.size < 2) return;
    const c = centroid();
    const s = spread(c);
    if (m.kind === null) {
      if (Math.abs(s - m.s0) > PINCH_SLOP) m.kind = "pinch";
      else if (Math.hypot(c.x - m.c0.x, c.y - m.c0.y) > TAP_SLOP) m.kind = "scroll";
      else return;
    }
    if (m.kind === "three") {
      if (Math.hypot(c.x - m.c0.x, c.y - m.c0.y) > TAP_SLOP) m.far = true;
    } else if (m.kind === "pinch") {
      out({ a: "pinch", k: s / m.s, x: c.x, y: c.y, dx: c.x - m.c.x, dy: c.y - m.c.y });
    } else {
      m.acc.x += c.x - m.c.x;
      m.acc.y += c.y - m.c.y;
      const sy = Math.trunc(m.acc.y / SCROLL_STEP);
      const sx = Math.trunc(m.acc.x / SCROLL_STEP);
      if (sy || sx) {
        m.acc.y -= sy * SCROLL_STEP;
        m.acc.x -= sx * SCROLL_STEP;
        out({ a: "scroll", dy: sy, dx: -sx });
      }
    }
    m.c = c;
    m.s = s;
  };
  const tapAt = (b) => {
    if (opt.mode() === "direct") out({ a: "point", x: g.multi.c.x, y: g.multi.c.y });
    out({ a: "click", b });
  };
  const multiEnd = (t) => {
    const m = g.multi;
    if (m.kind === "pinch") out({ a: "pinchEnd" });
    const dur = t - g.t0;
    if (m.kind === "three" && !m.far && dur <= MULTI_TAP_MS + 100) tapAt(4);
    if (m.kind !== null || g.max !== 2 || dur > MULTI_TAP_MS) return;
    if (!opt.zoomed()) { tapAt(2); return; }
    if (g.twoTimer) {
      opt.cancel(g.twoTimer);
      g.twoTimer = 0;
      out({ a: "fit" });
      return;
    }
    const direct = opt.mode() === "direct";
    const c = m.c;
    g.twoTimer = opt.timer(() => {
      g.twoTimer = 0;
      if (direct) out({ a: "point", x: c.x, y: c.y });
      out({ a: "click", b: 2 });
    }, DOUBLE_MS);
  };
  const onHold = () => {
    g.hold = 0;
    if (g.kind !== null || g.pts.size !== 1) return;
    const p = g.pts.values().next().value;
    out({ a: "point", x: p.x, y: p.y });
    out({ a: "click", b: 2 });
    g.kind = "done";
  };
  const finish = () => {
    out({ a: "end" });
    g.kind = null;
    g.multi = null;
  };

  return {
    down(id, x, y, t) {
      if (!g.pts.size) {
        g.kind = null;
        g.max = 0;
        g.t0 = t;
        g.lt = t;
        g.multi = null;
      }
      g.pts.set(id, { x, y, x0: x, y0: y });
      g.max = Math.max(g.max, g.pts.size);
      if (g.pts.size === 1) {
        if (opt.mode() === "direct") {
          g.hold = opt.timer(onHold, HOLD_MS);
        } else {
          g.tapDrag = !!g.last && t - g.last.t < DOUBLE_MS && Math.hypot(x - g.last.x, y - g.last.y) < 40;
        }
        return;
      }
      if (g.kind === null || g.kind === "move") {
        startMulti();
      } else if (g.kind === "multi") {
        rebase();
        if (g.pts.size >= 3 && g.multi.kind === null) g.multi.kind = "three";
      }
    },
    move(id, x, y, t) {
      const p = g.pts.get(id);
      if (!p) return;
      const px = p.x, py = p.y;
      p.x = x;
      p.y = y;
      if (g.kind === "multi") { multiMove(); return; }
      if (g.pts.size > 1 || g.kind === "done") return;
      if (g.kind === null) {
        if (Math.hypot(x - p.x0, y - p.y0) <= TAP_SLOP) return;
        cancelHold();
        if (opt.mode() === "direct") {
          g.kind = "press";
          out({ a: "point", x: p.x0, y: p.y0 });
          out({ a: "press", b: 1 });
          out({ a: "point", x, y });
          return;
        }
        g.kind = g.tapDrag ? "drag" : "move";
        if (g.kind === "drag") out({ a: "press", b: 1 });
        out({ a: "move", dx: x - p.x0, dy: y - p.y0, dt: t - g.t0 });
        g.lt = t;
        return;
      }
      if (g.kind === "press") { out({ a: "point", x, y }); return; }
      out({ a: "move", dx: x - px, dy: y - py, dt: t - g.lt });
      g.lt = t;
    },
    up(id, x, y, t) {
      const p = g.pts.get(id);
      if (!p) return;
      g.pts.delete(id);
      if (g.kind === "multi" && g.pts.size) { rebase(); return; }
      if (g.pts.size) return;
      cancelHold();
      const k = g.kind;
      if (k === null) {
        const direct = opt.mode() === "direct";
        if (direct || t - g.t0 <= TAP_MS) {
          if (direct) out({ a: "point", x: p.x0, y: p.y0 });
          out({ a: "click", b: 1 });
          g.last = g.tapDrag ? null : { t, x: p.x0, y: p.y0 };
        }
      } else if (k === "drag" || k === "press") {
        out({ a: "release" });
      } else if (k === "multi") {
        multiEnd(t);
      }
      if (k !== null) g.last = null;
      finish();
    },
    cancel(id) {
      if (!g.pts.delete(id) || g.pts.size) return;
      cancelHold();
      if (g.kind === "drag" || g.kind === "press") out({ a: "release" });
      if (g.kind === "multi" && g.multi.kind === "pinch") out({ a: "pinchEnd" });
      finish();
    },
    reset() {
      cancelHold();
      if (g.twoTimer) opt.cancel(g.twoTimer);
      g.twoTimer = 0;
      g.pts.clear();
      g.last = null;
      g.kind = null;
      g.multi = null;
    },
  };
}

/* Zoom */

const zoom = {
  s: 1,
  x: 0,
  y: 0,
  shown: 1,
  apply() {
    this.shown = this.s;
    const t = this.s === 1 ? "" : `translate(${this.x}px, ${this.y}px) scale(${this.s})`;
    video.style.transform = t;
    rtcVideo.style.transform = t;
    $("zoom-pill").hidden = this.s === 1;
    $("zoom-pill").textContent = this.s.toFixed(1) + "x";
    touchCursor.place();
  },
  // clamp keeps the picture over the whole screen, or centered on an
  // axis where it is smaller than the screen.
  clamp() {
    const r = screenEl.getBoundingClientRect();
    const p = picRect();
    const fit = (pos, size, shown) => {
      const pic0 = shown / this.shown;
      const pic = pic0 * this.s;
      const start = (size - pic0) / 2 * this.s;
      if (pic <= size) return (size - pic) / 2 - start;
      return Math.min(-start, Math.max(size - pic - start, pos));
    };
    this.x = fit(this.x, r.width, p.w);
    this.y = fit(this.y, r.height, p.h);
  },
  // pinch zooms by k so that the picture point that was under the
  // fingers at (cx - dx, cy - dy) is under them at (cx, cy) again.
  pinch(k, cx, cy, dx, dy) {
    const r = screenEl.getBoundingClientRect();
    const x = cx - r.left, y = cy - r.top;
    const s = Math.max(1, Math.min(6, this.s * k));
    const f = s / this.s;
    this.x = x - (x - dx - this.x) * f;
    this.y = y - (y - dy - this.y) * f;
    this.s = s;
    this.clamp();
    this.apply();
  },
  settle() { if (this.s < 1.05) this.fit(); },
  fit() {
    this.s = 1;
    this.x = this.y = 0;
    this.apply();
  },
  // follow pans the zoomed picture so that the point x, y (relative to the
  // screen) keeps a margin from the edges.
  follow(x, y) {
    if (this.s === 1) return;
    const r = screenEl.getBoundingClientRect();
    const mx = r.width * 0.15, my = r.height * 0.15;
    const ox = this.x, oy = this.y;
    if (x < mx) this.x += mx - x;
    else if (x > r.width - mx) this.x -= x - (r.width - mx);
    if (y < my) this.y += my - y;
    else if (y > r.height - my) this.y -= y - (r.height - my);
    this.clamp();
    if (this.x !== ox || this.y !== oy) this.apply();
  },
};

/* Touch mouse */

const touch = {
  mode: load("touch-mode") === "direct" ? "direct" : "trackpad",
  pos: { x: 0.5, y: 0.5 },
  on: false,
};

const touchCursor = {
  el: $("touch-cursor"),
  fade: 0,
  // where returns the trackpad pointer relative to the screen.
  where() {
    const p = picRect();
    const s = screenEl.getBoundingClientRect();
    return { x: p.r.left + (p.r.width - p.w) / 2 + touch.pos.x * p.w - s.left, y: p.r.top + (p.r.height - p.h) / 2 + touch.pos.y * p.h - s.top };
  },
  place() {
    if (this.el.hidden) return;
    const w = this.where();
    this.el.style.transform = `translate(${w.x}px, ${w.y}px)`;
  },
  show() {
    clearTimeout(this.fade);
    this.el.hidden = false;
    this.el.classList.remove("faded");
    this.place();
  },
  lift() {
    clearTimeout(this.fade);
    this.fade = setTimeout(() => this.el.classList.add("faded"), 1000);
  },
};

function fracAbs(p) {
  const c = (v) => Math.max(0, Math.min(32767, Math.round(v * 32767)));
  return { x: c(p.x), y: c(p.y) };
}

function touchClick(b) {
  flush();
  if (touch.mode === "trackpad") send({ t: "m", ...fracAbs(touch.pos) });
  send({ t: "b", b });
  send({ t: "b", b: 0 });
  buttons = 0;
}

function touchAction(m) {
  switch (m.a) {
    case "move": {
      const p = picRect();
      const gain = trackpadGain(Math.hypot(m.dx, m.dy) / Math.max(1, m.dt));
      touch.pos.x = Math.max(0, Math.min(1, touch.pos.x + (m.dx * gain) / p.w));
      touch.pos.y = Math.max(0, Math.min(1, touch.pos.y + (m.dy * gain) / p.h));
      touchCursor.show();
      const w = touchCursor.where();
      zoom.follow(w.x, w.y);
      pendingMove = fracAbs(touch.pos);
      queue();
      keepPointerVisible();
      break;
    }
    case "point": {
      pendingMove = absPos({ clientX: m.x, clientY: m.y });
      touch.pos = { x: pendingMove.x / 32767, y: pendingMove.y / 32767 };
      queue();
      keepPointerVisible();
      break;
    }
    case "click":
      touchClick(m.b);
      break;
    case "press":
      flush();
      if (touch.mode === "trackpad") send({ t: "m", ...fracAbs(touch.pos) });
      buttons = m.b;
      send({ t: "b", b: buttons });
      break;
    case "release":
      flush();
      buttons = 0;
      send({ t: "b", b: 0 });
      break;
    case "scroll":
      send({ t: "w", dy: Math.max(-8, Math.min(8, m.dy)), dx: Math.max(-8, Math.min(8, m.dx)) });
      break;
    case "pinch":
      zoom.pinch(m.k, m.x, m.y, m.dx, m.dy);
      break;
    case "pinchEnd":
      zoom.settle();
      break;
    case "fit":
      zoom.fit();
      break;
    case "end":
      if (touch.mode === "trackpad" && !touchCursor.el.hidden) touchCursor.lift();
      break;
  }
}

const gestures = makeGestures({
  mode: () => touch.mode,
  zoomed: () => zoom.s > 1,
  timer: (f, ms) => setTimeout(f, ms),
  cancel: (id) => clearTimeout(id),
  out: touchAction,
});

function onTouchPointer(e, fn) {
  if (e.pointerType !== "touch") return;
  e.preventDefault();
  fn(e.pointerId, e.clientX, e.clientY, e.timeStamp);
}

screenEl.addEventListener("pointerdown", (e) => {
  if (e.pointerType !== "touch") return;
  setTouchUI();
  try { screenEl.setPointerCapture(e.pointerId); } catch (_) { /* gone */ }
  onTouchPointer(e, gestures.down);
});
screenEl.addEventListener("pointermove", (e) => onTouchPointer(e, gestures.move));
screenEl.addEventListener("pointerup", (e) => onTouchPointer(e, gestures.up));
screenEl.addEventListener("pointercancel", (e) => onTouchPointer(e, gestures.cancel));
// Without this the browser also sends mouse events for each tap.
screenEl.addEventListener("touchstart", (e) => e.preventDefault(), { passive: false });

const MODE_TEXT = {
  trackpad: "Trackpad: drag a finger to move the pointer, tap to click. Tap 2 fingers for a right click. Drag 2 fingers to scroll.",
  direct: "Direct touch: tap clicks where you tap. Hold for a right click. Drag 2 fingers to scroll.",
};

let modesTimer = 0;

function setTouchMode(mode) {
  touch.mode = mode;
  store("touch-mode", mode);
  gestures.reset();
  touchCursor.el.hidden = true;
  const b = $("btn-touch-mode");
  b.classList.toggle("active", mode === "trackpad");
  b.classList.toggle("direct", mode === "direct");
  const label = mode === "trackpad" ? "Mouse: trackpad" : "Mouse: direct touch";
  b.title = label;
  b.setAttribute("aria-label", label);
  for (const o of document.querySelectorAll("[data-touch-mode]")) o.classList.toggle("active", o.dataset.touchMode === mode);
  $("touch-modes-text").textContent = MODE_TEXT[mode];
}

function showModes() {
  $("touch-modes").hidden = false;
  clearTimeout(modesTimer);
  modesTimer = setTimeout(() => { $("touch-modes").hidden = true; }, 4000);
}

$("btn-touch-mode").addEventListener("click", () => {
  setTouchMode(touch.mode === "trackpad" ? "direct" : "trackpad");
  showModes();
});
for (const o of document.querySelectorAll("[data-touch-mode]")) {
  o.addEventListener("click", () => {
    setTouchMode(o.dataset.touchMode);
    showModes();
  });
}

const HELP_ROWS = {
  trackpad: [
    ["Drag 1 finger", "move the pointer"],
    ["Tap", "left click"],
    ["Tap 2 fingers", "right click"],
    ["Drag 2 fingers", "scroll"],
    ["Tap, then hold and drag", "drag with the button held"],
    ["Pinch", "zoom the picture"],
  ],
  direct: [
    ["Tap", "left click where you tap"],
    ["Drag 1 finger", "press and drag"],
    ["Hold 1 finger", "right click"],
    ["Tap 2 fingers", "right click"],
    ["Drag 2 fingers", "scroll"],
    ["Pinch", "zoom the picture"],
  ],
};

function showTouchHelp() {
  $("touch-help-title").textContent = touch.mode === "trackpad" ? "Trackpad mode" : "Direct touch mode";
  const t = $("touch-help-rows");
  t.replaceChildren();
  for (const [k, v] of HELP_ROWS[touch.mode]) {
    const tr = t.insertRow();
    tr.insertCell().textContent = k;
    tr.insertCell().textContent = v;
  }
  $("touch-help").hidden = false;
}

$("touch-help").addEventListener("click", () => {
  $("touch-help").hidden = true;
  store("touch-help", "1");
});
$("btn-touch-help").addEventListener("click", showTouchHelp);

// setTouchUI shows the touch controls, on a touch screen or after the
// first touch on the picture.
function setTouchUI() {
  if (touch.on) return;
  touch.on = true;
  for (const id of ["btn-touch-mode", "btn-kbd", "btn-touch-help"]) $(id).hidden = false;
  touchAppShown();
  viewportChanged();
}

function touchUI() { return touch.on; }

function touchAppShown() {
  if (touch.on && !$("app").hidden && load("touch-help") !== "1") showTouchHelp();
}

/* Phone keyboard */

const MOD_CODE = /^(Shift|Control|Alt|Meta)(Left|Right)$/;

// keyMods holds the modifiers of the key row: 1 is armed for the next key,
// 2 is locked until tapped again. They go down only around a key.
const keyMods = {
  st: new Map(),
  tap(code) {
    const v = ((this.st.get(code) || 0) + 1) % 3;
    if (v) this.st.set(code, v); else this.st.delete(code);
    this.show();
  },
  wrap(fn) {
    const mods = [...this.st.keys()];
    for (const c of mods) send({ t: "k", c, d: true });
    fn();
    for (const c of mods.reverse()) send({ t: "k", c, d: false });
    for (const [c, v] of this.st) if (v === 1) this.st.delete(c);
    this.show();
  },
  clear() {
    this.st.clear();
    this.show();
  },
  show() {
    for (const b of document.querySelectorAll("[data-mod]")) {
      const v = this.st.get(b.dataset.mod) || 0;
      b.classList.toggle("on", v > 0);
      b.classList.toggle("lock", v === 2);
      b.setAttribute("aria-pressed", v ? "true" : "false");
    }
  },
};

function tapKey(code, extra) {
  const ex = extra || [];
  keyMods.wrap(() => {
    for (const c of ex) send({ t: "k", c, d: true });
    send({ t: "k", c: code, d: true });
    send({ t: "k", c: code, d: false });
    for (const c of ex.slice().reverse()) send({ t: "k", c, d: false });
  });
}

// textEdit returns how a phone keyboard changed the field from before to
// after: back characters deleted at the end, then text inserted.
function textEdit(before, after) {
  const n = Math.min(before.length, after.length);
  let i = 0;
  while (i < n && before[i] === after[i]) i++;
  if (i > 0 && i < before.length && /[\uD800-\uDBFF]/.test(before[i - 1])) i--;
  return { back: [...before.slice(i)].length, text: after.slice(i) };
}

function sendText(s) {
  const layout = load("paste-layout");
  const chars = [...s];
  for (let i = 0; i < chars.length; i += 64) {
    const m = { t: "text", s: chars.slice(i, i + 64).join("") };
    if (layout) m.layout = layout;
    send(m);
  }
}

// typeText types text inserted by the phone keyboard. A modifier of the
// key row applies to the next character, so Ctrl then "c" is Ctrl+C.
function typeText(text) {
  let run = "";
  const done = () => { if (run) sendText(run); run = ""; };
  for (const ch of text) {
    if (ch === "\n") {
      done();
      tapKey("Enter");
    } else if (keyMods.st.size) {
      done();
      keyMods.wrap(() => sendText(ch));
    } else {
      run += ch;
    }
  }
  done();
}

function applyEdit(ed) {
  for (let i = 0; i < ed.back; i++) tapKey("Backspace");
  if (ed.text) typeText(ed.text);
}

// The field always holds SENTINEL before the current word, so that a
// Backspace on an empty field still reaches the page, and the keyboard can
// replace the current word (swipe typing) as Backspaces plus new text.
const SENTINEL = " ";

const phoneKbd = {
  el: $("kbd-input"),
  prev: SENTINEL,
  composing: false,
  open: false,
  seenInset: false,
  reset() {
    this.el.value = SENTINEL;
    this.prev = SENTINEL;
    try { this.el.setSelectionRange(SENTINEL.length, SENTINEL.length); } catch (_) { /* not focused */ }
  },
  input() {
    const now = this.el.value;
    const ed = textEdit(this.prev, now);
    this.prev = now;
    applyEdit(ed);
    if (!this.composing && (!now.startsWith(SENTINEL) || /\s$/.test(now.slice(SENTINEL.length)) || now.length > 40)) this.reset();
  },
  show(open) {
    this.open = open;
    $("keyrow").hidden = !open;
    $("btn-kbd").classList.toggle("active", open);
    $("btn-kbd").setAttribute("aria-pressed", open ? "true" : "false");
    $("app").classList.toggle("kbd-open", open);
    if (!open) {
      this.seenInset = false;
      $("keys-extra").hidden = true;
      $("keys-more").classList.remove("active");
    }
    viewportChanged();
  },
};

phoneKbd.el.addEventListener("input", () => phoneKbd.input());
phoneKbd.el.addEventListener("compositionstart", () => { phoneKbd.composing = true; });
phoneKbd.el.addEventListener("compositionend", () => {
  phoneKbd.composing = false;
  phoneKbd.input();
});
phoneKbd.el.addEventListener("keydown", (e) => {
  if (e.isComposing || e.keyCode === 229 || !e.code || e.code === "Unidentified" || MOD_CODE.test(e.code)) return;
  const combo = e.ctrlKey || e.altKey || e.metaKey;
  if (!combo && (e.key.length === 1 || e.code === "Backspace" || e.code === "Enter")) return;
  e.preventDefault();
  const extra = [];
  if (e.ctrlKey) extra.push("ControlLeft");
  if (e.altKey) extra.push("AltLeft");
  if (e.shiftKey) extra.push("ShiftLeft");
  if (e.metaKey) extra.push("MetaLeft");
  tapKey(e.code, extra.filter((c) => !keyMods.st.has(c)));
});
phoneKbd.el.addEventListener("blur", () => { if (phoneKbd.open) phoneKbd.show(false); });

$("btn-kbd").addEventListener("click", () => {
  if (phoneKbd.open) {
    phoneKbd.show(false);
    phoneKbd.el.blur();
    return;
  }
  phoneKbd.reset();
  phoneKbd.el.focus({ preventScroll: true });
  phoneKbd.reset();
  phoneKbd.show(true);
});

// Taps on these controls must not take the focus from the text field, or
// the phone keyboard closes.
for (const el of [$("keyrow"), $("btn-kbd"), $("btn-touch-mode")]) {
  el.addEventListener("pointerdown", (e) => e.preventDefault());
  el.addEventListener("mousedown", (e) => e.preventDefault());
}

$("keyrow").addEventListener("click", (e) => {
  const b = e.target.closest("button");
  if (!b) return;
  if (b.dataset.key) tapKey(b.dataset.key);
  else if (b.dataset.mod) keyMods.tap(b.dataset.mod);
  else if (b.id === "keys-more") {
    $("keys-extra").hidden = !$("keys-extra").hidden;
    b.classList.toggle("active", !$("keys-extra").hidden);
    b.setAttribute("aria-expanded", $("keys-extra").hidden ? "false" : "true");
    viewportChanged();
  } else if (b.id === "keys-cad") sendCtrlAltDel();
});

$("btn-release").addEventListener("click", () => keyMods.clear());

/* Layout on phones */

// keepPointerVisible moves the picture up when the key row and the phone
// keyboard cover the pointer, in the compact layout where they overlay it.
let pictureShift = 0;

function keepPointerVisible() {
  const app = $("app");
  const main = document.querySelector(".main");
  let shift = 0;
  if (phoneKbd.open && app.classList.contains("compact")) {
    const covered = (parseFloat(app.style.getPropertyValue("--kb")) || 0) + $("keyrow").offsetHeight;
    const p = picRect();
    const s = screenEl.getBoundingClientRect();
    const y = main.offsetTop + screenEl.offsetTop + p.r.top + (p.r.height - p.h) / 2 - s.top + touch.pos.y * p.h;
    shift = Math.round(Math.max(0, Math.min(covered + 40, y + 40 - (app.clientHeight - covered))));
  }
  if (shift === pictureShift) return;
  pictureShift = shift;
  main.style.transform = shift ? `translateY(${-shift}px)` : "";
  touchCursor.place();
}

function viewportChanged() {
  const app = $("app");
  const vv = window.visualViewport;
  let inset = 0;
  if (vv) {
    inset = Math.max(0, Math.round(window.innerHeight - vv.height - vv.offsetTop));
    app.style.setProperty("--vvh", vv.height + "px");
    app.style.setProperty("--vvtop", vv.offsetTop + "px");
  }
  app.style.setProperty("--kb", inset + "px");
  if (phoneKbd.open && inset > 80) phoneKbd.seenInset = true;
  else if (phoneKbd.open && phoneKbd.seenInset && inset === 0) {
    phoneKbd.show(false);
    phoneKbd.el.blur();
    return;
  }
  const land = window.innerWidth > window.innerHeight && window.innerHeight <= 500;
  const compact = touch.on && (!!document.fullscreenElement || land);
  if (compact !== app.classList.contains("compact")) {
    app.classList.toggle("compact", compact);
    queueBarLayout();
  }
  keepPointerVisible();
  touchCursor.place();
}

window.addEventListener("resize", viewportChanged);
document.addEventListener("fullscreenchange", viewportChanged);
if (window.visualViewport) {
  window.visualViewport.addEventListener("resize", viewportChanged);
  window.visualViewport.addEventListener("scroll", viewportChanged);
}

setTouchMode(touch.mode);
if (typeof matchMedia === "function" && matchMedia("(pointer: coarse)").matches) setTouchUI();
