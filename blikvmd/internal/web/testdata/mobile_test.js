"use strict";

// Tests of the touch gestures and the phone keyboard in ui/mobile.js, run
// in the stand-in browser of uiharness.js.
// Run with: node --test internal/web/testdata/mobile_test.js

const test = require("node:test");
const assert = require("node:assert");
const { load } = require("./uiharness.js");

// recognizer returns a gesture recognizer of mode with its actions in
// acts and its timers in timers (run them with fire).
function recognizer(mode, zoomed = false) {
  const ev = load();
  const acts = [];
  const timers = new Map();
  let next = 1;
  const g = ev("makeGestures")({
    mode: () => mode,
    zoomed: () => zoomed,
    timer: (f) => { timers.set(next, f); return next++; },
    cancel: (id) => timers.delete(id),
    out: (a) => acts.push(a),
  });
  const fire = () => { for (const [id, f] of [...timers]) { timers.delete(id); f(); } };
  return { g, acts, fire, timers, names: () => acts.map((a) => a.a + (a.b ? a.b : "")).join(" ") };
}

test("trackpad: a tap is a left click and a drag only moves the pointer", () => {
  const r = recognizer("trackpad");
  r.g.down(1, 100, 100, 0);
  r.g.up(1, 102, 101, 80);
  assert.strictEqual(r.names(), "click1 end");
  r.acts.length = 0;
  r.g.down(1, 100, 100, 1000);
  r.g.move(1, 130, 100, 1020);
  r.g.move(1, 140, 110, 1040);
  r.g.up(1, 140, 110, 1060);
  assert.strictEqual(r.names(), "move move end");
  assert.deepStrictEqual([r.acts[0].dx, r.acts[1].dx, r.acts[1].dy, r.acts[1].dt], [30, 10, 10, 20]);
});

test("trackpad: tap, then hold and drag, drags with the left button held", () => {
  const r = recognizer("trackpad");
  r.g.down(1, 100, 100, 0);
  r.g.up(1, 100, 100, 60);
  r.g.down(1, 104, 102, 200);
  r.g.move(1, 150, 102, 260);
  r.g.up(1, 150, 102, 400);
  assert.strictEqual(r.names(), "click1 end press1 move release end");
});

test("trackpad: a double tap is two clicks and a third tap is not a drag", () => {
  const r = recognizer("trackpad");
  for (const t of [0, 150, 300]) {
    r.g.down(1, 100, 100, t);
    r.g.up(1, 100, 100, t + 50);
  }
  r.g.down(1, 100, 100, 420);
  r.g.move(1, 160, 100, 440);
  r.g.up(1, 160, 100, 460);
  assert.strictEqual(r.names(), "click1 end click1 end click1 end press1 move release end");
});

test("2 and 3 finger taps are right and middle clicks", () => {
  const r = recognizer("trackpad");
  r.g.down(1, 100, 100, 0);
  r.g.down(2, 160, 100, 20);
  r.g.up(1, 100, 100, 120);
  r.g.up(2, 160, 100, 130);
  r.g.down(1, 100, 100, 1000);
  r.g.down(2, 160, 100, 1010);
  r.g.down(3, 220, 100, 1020);
  r.g.up(3, 220, 100, 1100);
  r.g.up(2, 160, 100, 1110);
  r.g.up(1, 100, 100, 1120);
  assert.strictEqual(r.names(), "click2 end click4 end");
});

test("a 2 finger drag scrolls the way the fingers move", () => {
  const r = recognizer("trackpad");
  r.g.down(1, 100, 300, 0);
  r.g.down(2, 160, 300, 10);
  for (let i = 1; i <= 6; i++) {
    r.g.move(1, 100, 300 - 20 * i, 10 + 16 * i);
    r.g.move(2, 160, 300 - 20 * i, 10 + 16 * i);
  }
  r.g.up(1, 100, 180, 200);
  r.g.up(2, 160, 180, 200);
  const scroll = r.acts.filter((a) => a.a === "scroll");
  assert.ok(scroll.length > 0);
  assert.strictEqual(scroll.reduce((s, a) => s + a.dy, 0), -5);
  assert.ok(scroll.every((a) => a.dx === 0));
  assert.ok(!r.acts.some((a) => a.a === "click"));
});

test("a pinch zooms and a 2 finger double tap fits the picture when zoomed in", () => {
  const r = recognizer("trackpad", true);
  r.g.down(1, 100, 100, 0);
  r.g.down(2, 140, 100, 10);
  r.g.move(2, 200, 100, 40);
  r.g.move(2, 240, 100, 60);
  r.g.up(1, 100, 100, 80);
  r.g.up(2, 240, 100, 90);
  const pinch = r.acts.filter((a) => a.a === "pinch");
  assert.ok(pinch.length === 2 && pinch.every((a) => a.k > 1));
  assert.strictEqual(r.acts[r.acts.length - 2].a, "pinchEnd");
  r.acts.length = 0;
  for (const t of [1000, 1200]) {
    r.g.down(1, 100, 100, t);
    r.g.down(2, 160, 100, t + 10);
    r.g.up(1, 100, 100, t + 60);
    r.g.up(2, 160, 100, t + 70);
  }
  assert.strictEqual(r.names(), "end fit end");
  r.acts.length = 0;
  r.g.down(1, 100, 100, 3000);
  r.g.down(2, 160, 100, 3010);
  r.g.up(1, 100, 100, 3060);
  r.g.up(2, 160, 100, 3070);
  r.fire();
  assert.strictEqual(r.names(), "end click2");
});

test("direct touch: tap clicks at the finger, hold right clicks, drag presses", () => {
  const r = recognizer("direct");
  r.g.down(1, 50, 60, 0);
  r.g.up(1, 50, 60, 100);
  assert.strictEqual(r.names(), "point click1 end");
  assert.deepStrictEqual([r.acts[0].x, r.acts[0].y], [50, 60]);
  r.acts.length = 0;
  r.g.down(1, 70, 80, 1000);
  r.fire();
  r.g.move(1, 120, 80, 1600);
  r.g.up(1, 120, 80, 1700);
  assert.strictEqual(r.names(), "point click2 end");
  r.acts.length = 0;
  r.g.down(1, 70, 80, 3000);
  r.g.move(1, 100, 80, 3050);
  r.g.move(1, 130, 80, 3100);
  assert.strictEqual(r.timers.size, 0);
  r.g.up(1, 130, 80, 3150);
  assert.strictEqual(r.names(), "point press1 point point release end");
});

test("a cancelled drag releases the button", () => {
  const r = recognizer("direct");
  r.g.down(1, 70, 80, 0);
  r.g.move(1, 120, 80, 50);
  r.g.cancel(1);
  assert.strictEqual(r.names(), "point press1 point release end");
});

test("the trackpad speeds up with the finger", () => {
  const ev = load();
  const gain = ev("trackpadGain");
  assert.strictEqual(gain(0), 1);
  assert.ok(gain(0.5) > 1 && gain(0.5) < gain(1));
  assert.strictEqual(gain(5), 2.5);
});

function hid(ev) {
  ev("globalThis.__sent = []; ws = { readyState: 1, send: (m) => globalThis.__sent.push(JSON.parse(m)) }");
  return () => ev("__sent").map((m) => (m.t === "k" ? (m.d ? "+" : "-") + m.c : m.t === "text" ? JSON.stringify(m.s) : m.t)).join(" ");
}

test("a key row modifier applies to the next key only, a second tap locks it", () => {
  const ev = load();
  const sent = hid(ev);
  ev("keyMods.tap('ControlLeft'); tapKey('KeyC'); tapKey('KeyV')");
  assert.strictEqual(sent(), "+ControlLeft +KeyC -KeyC -ControlLeft +KeyV -KeyV");
  ev("__sent.length = 0; keyMods.tap('AltLeft'); keyMods.tap('AltLeft'); tapKey('Tab'); tapKey('Tab')");
  assert.strictEqual(sent(), "+AltLeft +Tab -Tab -AltLeft +AltLeft +Tab -Tab -AltLeft");
  ev("__sent.length = 0; keyMods.tap('AltLeft'); tapKey('Tab')");
  assert.strictEqual(sent(), "+Tab -Tab");
  assert.strictEqual(ev("keyMods.st.size"), 0);
});

test("text edits become Backspaces and new text", () => {
  const ev = load();
  const edit = (a, b) => { const e = ev("textEdit")(a, b); return [e.back, e.text]; };
  assert.deepStrictEqual(edit(" hel", " hell"), [0, "l"]);
  assert.deepStrictEqual(edit(" teh", " the "), [2, "he "]);
  assert.deepStrictEqual(edit(" ab", " "), [2, ""]);
  assert.deepStrictEqual(edit(" ", ""), [1, ""]);
  assert.deepStrictEqual(edit(" \u{1F600}", " \u{1F601}"), [1, "\u{1F601}"]);
});

test("the phone keyboard types what it inserts, in order", () => {
  const ev = load();
  const sent = hid(ev);
  const field = ev("$('kbd-input')");
  const type = (v) => { field.value = v; field.dispatch("input", {}); };
  ev("phoneKbd.reset()");
  type(" h");
  type(" hi");
  type(" h");
  type(" hello ");
  assert.strictEqual(field.value, " ");
  type("");
  type(" \n");
  assert.strictEqual(sent(), '"h" "i" +Backspace -Backspace "ello " +Backspace -Backspace +Enter -Enter');
  ev("__sent.length = 0; keyMods.tap('ControlLeft')");
  type(" cv");
  assert.strictEqual(sent(), '+ControlLeft "c" -ControlLeft "v"');
});

test("a long insert is split into messages the server accepts", () => {
  const ev = load();
  hid(ev);
  ev("typeText('x'.repeat(150))");
  assert.strictEqual(ev("__sent").map((m) => m.s.length).join(" "), "64 64 22");
});

test("a key from a hardware keyboard on the text field keeps its modifiers", () => {
  const ev = load();
  const sent = hid(ev);
  const field = ev("$('kbd-input')");
  let prevented = 0;
  const key = (e) => field.dispatch("keydown", { keyCode: 0, repeat: false, ctrlKey: false, altKey: false, shiftKey: false, metaKey: false, preventDefault() { prevented++; }, ...e });
  key({ code: "KeyA", key: "a" });
  key({ code: "Unidentified", key: "Unidentified", keyCode: 229 });
  key({ code: "ArrowLeft", key: "ArrowLeft", shiftKey: true });
  key({ code: "KeyC", key: "c", ctrlKey: true });
  assert.strictEqual(prevented, 2);
  assert.strictEqual(sent(), "+ShiftLeft +ArrowLeft -ArrowLeft -ShiftLeft +ControlLeft +KeyC -KeyC -ControlLeft");
});
