"use strict";

// Simulates the automatic video choice (ui/videoauto.js) on modeled links.
// Run with: node --test internal/web/testdata/videoauto_test.js

const test = require("node:test");
const assert = require("node:assert");
const path = require("node:path");
const { AUTO_CFG, autoInit, autoStep } = require(path.join(__dirname, "..", "ui", "videoauto.js"));

function rng(seed) {
  let x = seed >>> 0;
  return () => {
    x = (x * 1664525 + 1013904223) >>> 0;
    return x / 4294967296;
  };
}

const BUSY = { need: 60e6, fps: 30 };
const STILL = { need: 0.4e6, fps: 1 };

// run simulates secs seconds. capacity(t) is the link rate in bit/s and
// screen(t) gives the MJPEG need and the frames per second the board
// sends. While sharp, data that the link cannot carry waits in a 4 MB
// socket buffer (the delay grows) and then frames are lost (fewer arrive).
// While saving, the H.264 estimate measures linkShare of the capacity
// (85% on the board with a busy screen; small frames measure much less),
// give or take 5%, from 2 s after the switch. A whole-frame probe measures
// 90 to 100% of the capacity, a small one half of that (TCP ramps up), and
// reports in the next sample, or 0 when the UI aborts it because it runs
// below its minimum rate.
function run(secs, capacity, screen, seed = 1, ok = () => true, linkShare = 0.85) {
  const r = rng(seed);
  let st = autoInit();
  st.since = 0;
  let q = 0;
  let modeAt = 0;
  const switches = [];
  const modes = [];
  let probes = 0;
  let probeBytes = 0;
  let probe = null;
  for (let t = 0; t < secs; t++) {
    const c = capacity(t);
    const sc = screen(t);
    let fps = null;
    let lag = null;
    let link = 0;
    let linkSent = 0;
    const age = t - modeAt;
    if (st.mode === "sharp") {
      const buf = 32e6;
      const offered = sc.need + q;
      const carried = Math.min(c, offered);
      q = Math.min(buf, offered - carried);
      fps = sc.fps * Math.min(1, carried / sc.need);
      lag = (q / c) * 1000 + 20 * (r() - 0.5);
    } else {
      q = 0;
      if (age >= 2) link = (typeof linkShare === "function" ? linkShare(t) : linkShare) * c * (0.95 + 0.1 * r());
      linkSent = Math.min(link, 0.9 * c);
    }
    const o = ok(t);
    const prev = st.mode;
    st = autoStep(st, { t, ok: o === true, why: o === true ? "" : o, age, fps, sentFps: sc.fps, lag, need: sc.need * (0.9 + 0.2 * r()), link, linkSent, probe });
    probe = null;
    if (st.probeNow) {
      probes++;
      probeBytes += (st.probeNow.bytes || 250000) + (st.probeNow.warm ? AUTO_CFG.probeSmall : 0);
      probe = c * (st.probeNow.bytes ? 0.5 : 1) * (0.9 + 0.1 * r());
      if (probe < st.probeNow.minRate) probe = 0;
    }
    assert.ok(st.reason, "every step has a reason");
    if (st.mode !== prev) {
      switches.push([t, st.mode, st.reason]);
      modeAt = t;
    }
    modes.push(st.mode);
  }
  return { switches, modes, last: st, probes, probeBytes };
}

function minGap(sw) {
  let g = Infinity;
  for (let i = 1; i < sw.length; i++) g = Math.min(g, sw[i][0] - sw[i - 1][0]);
  return g;
}

test("LAN: a busy or still screen stays sharp", () => {
  const r = run(600, () => 94e6 * (0.97 + 0.03 * Math.sin(0)), (t) => (Math.floor(t / 45) % 2 ? BUSY : STILL));
  assert.deepStrictEqual(r.switches, []);
});

test("20 Mbit/s: saves bandwidth within 10 s and stays, probing rarely", () => {
  const r = run(600, () => 20e6, () => BUSY);
  assert.strictEqual(r.switches.length, 1, JSON.stringify(r.switches));
  assert.strictEqual(r.switches[0][1], "saver");
  assert.ok(r.switches[0][0] <= 10, `switched at ${r.switches[0][0]} s`);
  assert.ok(r.probes <= 10, `${r.probes} probes`);
  assert.strictEqual(r.probeBytes, r.probes * AUTO_CFG.probeSmall, "only small probes on a slow link");
  console.log(`20 Mbit/s: ${r.probes} probes in 600 s`);
});

test("a link estimate from tiny frames does not stop the probes", () => {
  // The estimate reads 0.1 Mbit/s while the stream sends almost nothing
  // (seen with the demo's software encoder after congestion).
  let st = { ...autoInit(), mode: "saver", since: 0 };
  let probes = 0;
  for (let t = 0; t < 300; t++) {
    st = autoStep(st, { t, ok: true, age: t, fps: null, sentFps: 30, lag: null, need: 60e6, link: 0.1e6, linkSent: 0.01e6, probe: st.probeNow ? 90e6 : null });
    if (st.probeNow) probes++;
  }
  assert.strictEqual(st.mode, "sharp", st.reason);
  assert.ok(probes >= 4);
});

test("5 Mbit/s: no probes at all", () => {
  const r = run(600, () => 5e6, () => BUSY);
  assert.strictEqual(r.switches.length, 1, JSON.stringify(r.switches));
  assert.strictEqual(r.probes, 0);
});

test("a link that drops and recovers switches once each way", () => {
  const cap = (t) => (t >= 60 && t < 180 ? 15e6 : 94e6);
  const r = run(400, cap, () => BUSY);
  assert.strictEqual(r.switches.length, 2, JSON.stringify(r.switches));
  assert.strictEqual(r.switches[0][1], "saver");
  assert.ok(r.switches[0][0] >= 60 && r.switches[0][0] <= 70, `down at ${r.switches[0][0]} s`);
  assert.strictEqual(r.switches[1][1], "sharp");
  assert.ok(r.switches[1][0] >= 180 && r.switches[1][0] <= 200, `up at ${r.switches[1][0]} s`);
});

test("a link that recovers is found by probes when H.264 measures it low", () => {
  const cap = (t) => (t >= 60 && t < 180 ? 15e6 : 94e6);
  const r = run(400, cap, () => BUSY, 1, () => true, 0.25);
  assert.strictEqual(r.switches.length, 2, JSON.stringify(r.switches));
  assert.strictEqual(r.switches[1][1], "sharp");
  assert.ok(r.switches[1][0] >= 180 && r.switches[1][0] <= 200, `up at ${r.switches[1][0]} s`);
  assert.match(r.switches[1][2], /probes/);
});

test("a faster H.264 link starts a probe round at once", () => {
  // The link drops for 10 minutes, so failed probes back off to the
  // longest interval, then recovers: the return must not wait for it.
  // After the recovery H.264 frames are small and measure half of the
  // link: more than twice the rate before, but too little for the
  // estimate alone.
  const cap = (t) => (t >= 60 && t < 660 ? 20e6 : 94e6);
  const r = run(900, cap, () => BUSY, 1, () => true, (t) => (t < 660 ? 0.9 : 0.5));
  assert.strictEqual(r.switches.length, 2, JSON.stringify(r.switches));
  assert.ok(r.switches[1][0] - 660 <= 30, `up ${r.switches[1][0] - 660} s after the recovery`);
});

test("40 Mbit/s: sharp while still, saves bandwidth when busy", () => {
  const r = run(300, () => 40e6, (t) => (t < 90 ? STILL : BUSY));
  assert.strictEqual(r.switches.length, 1, JSON.stringify(r.switches));
  assert.strictEqual(r.switches[0][1], "saver");
  assert.ok(r.switches[0][0] >= 90 && r.switches[0][0] <= 100, `down at ${r.switches[0][0]} s`);
  assert.ok(r.modes.slice(0, 90).every((m) => m === "sharp"));
});

test("short dips on a fast link do not flap", () => {
  // Each second the link drops to 25 Mbit/s with 12% chance. Clusters of
  // dips that hold the picture back for most of 8 s may switch once, but
  // never back and forth.
  let quiet = 0;
  for (let seed = 1; seed <= 20; seed++) {
    const r = rng(seed * 7919);
    const dips = [];
    for (let t = 0; t < 600; t++) dips.push(r() < 0.12);
    const res = run(600, (t) => (dips[t] ? 25e6 : 94e6), () => ({ need: 50e6, fps: 30 }), seed);
    assert.ok(res.switches.length <= 2, `seed ${seed}: ${JSON.stringify(res.switches)}`);
    if (!res.switches.length) quiet++;
  }
  console.log(`dips: ${quiet} of 20 runs without a switch`);
  assert.ok(quiet >= 15, `${quiet} of 20 runs without a switch`);
});

test("a link that hovers near the need does not flap", () => {
  // Each second the link has a random rate from 40 to 90 Mbit/s and MJPEG
  // needs 55: sometimes enough, often not. Returns may happen, but rarely.
  let total = 0;
  for (let seed = 1; seed <= 20; seed++) {
    const r = rng(seed * 104729);
    const res = run(1800, () => 40e6 + 50e6 * r(), () => ({ need: 55e6, fps: 30 }), seed);
    total += res.switches.length;
    const sw = JSON.stringify(res.switches.map((x) => [x[0], x[1]]));
    assert.ok(res.switches.length <= 8, `seed ${seed}: ${sw}`);
    assert.ok(minGap(res.switches) >= AUTO_CFG.windowS, `seed ${seed}: ${sw}`);
    for (let i = 1; i < res.switches.length; i++) {
      if (res.switches[i][1] === "sharp") assert.ok(res.switches[i][0] - res.switches[i - 1][0] >= AUTO_CFG.dwellS, `seed ${seed}: ${sw}`);
    }
  }
  console.log(`hover: ${total / 20} switches per 30 min on average`);
});

test("returns that fail wait longer each time", () => {
  // The H.264 estimate sees a fast link, but MJPEG cannot keep up (for
  // example a link that only bursts): each return fails.
  let st = autoInit();
  st.since = 0;
  const ups = [];
  let modeAt = 0;
  for (let t = 0; t < 1200; t++) {
    const prev = st.mode;
    const sharp = st.mode === "sharp";
    st = autoStep(st, { t, ok: true, age: t - modeAt, fps: sharp ? 10 : null, sentFps: 30, lag: sharp ? 600 : null, need: 40e6, link: sharp ? 0 : 90e6 });
    if (st.mode !== prev) {
      modeAt = t;
      if (st.mode === "sharp") ups.push(t);
    }
  }
  const gaps = ups.slice(1).map((u, i) => u - ups[i]);
  assert.ok(ups.length >= 3 && ups.length <= 8, `ups ${ups}`);
  for (let i = 1; i < gaps.length; i++) assert.ok(gaps[i] >= gaps[i - 1], `gaps ${gaps}`);
});

test("without a playable saver stream it stays sharp and says why", () => {
  const r = run(120, () => 10e6, () => BUSY, 1, () => "no H.264 decoder");
  assert.deepStrictEqual(r.switches, []);
  assert.match(r.last.reason, /no H\.264 decoder/);
});

test("the saver stream failing goes back to sharp", () => {
  const r = run(200, () => 10e6, () => BUSY, 1, (t) => (t < 100 ? true : "it stopped"));
  assert.strictEqual(r.switches.length, 2, JSON.stringify(r.switches));
  assert.strictEqual(r.last.mode, "sharp");
});
