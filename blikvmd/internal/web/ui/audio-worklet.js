"use strict";

// Audio worklet processors for audio.js.
//
// blikvmd-player plays the decoded packets of the audio socket. Each chunk
// comes with the AudioContext time at which its first sample should be
// heard. The player follows that schedule: when it runs early or late it
// plays slightly slower or faster, so the buffer absorbs network jitter
// and the drift between the board's clock and the sound card's without
// clicks. The correction for an error is at most MAX_STRETCH (3.5 cents,
// as a slow wobble); the learned drift may reach MAX_DRIFT, since a
// constant pitch offset is not heard; when it is more than RESYNC seconds off,
// for example after lost packets, it waits in silence or skips ahead.
//
// blikvmd-tap passes its input through (the WebRTC path).
//
// Both report onsets of loud sounds after silence ("clicks") with the
// context time at which they are played, for the latency test.

const MAX_STRETCH = 0.002;
const MAX_DRIFT = 0.01;
const GAIN = 0.05;
const GAIN_I = 0.005;
const RESYNC = 0.06;

class ClickDetector {
  constructor() { this.quiet = 0; this.peak = 0; }

  // scan returns the offset of the first onset in the block, or -1.
  scan(ch, n) {
    let hit = -1;
    for (let i = 0; i < n; i++) {
      const v = Math.abs(ch[i]);
      if (v > this.peak) this.peak = v;
      if (v > 0.3 && this.quiet > sampleRate * 0.05 && hit < 0) hit = i;
      this.quiet = v > 0.3 ? 0 : this.quiet + 1;
    }
    return hit;
  }
}

class Player extends AudioWorkletProcessor {
  constructor() {
    super();
    this.q = [];
    this.pos = 0;
    this.ratio = 1;
    this.ratioAvg = 1;
    this.integ = 0;
    this.hold = 0;
    this.err = 0;
    this.playing = false;
    this.underruns = 0;
    this.resyncs = 0;
    this.lastReport = 0;
    this.clicks = new ClickDetector();
    this.port.onmessage = (e) => {
      const m = e.data;
      if (m.stop) { this.stopped = true; this.q = []; return; }
      if (m.reset) { this.q = []; this.pos = 0; this.playing = false; this.integ = 0; return; }
      this.q.push(m);
      while (this.q.length > 400) this.q.shift();
    };
  }

  queuedSamples() {
    let n = -this.pos;
    for (const c of this.q) n += c.l.length;
    return n;
  }

  // sample reads channel ch at fractional position p of the queue.
  sample(ch, p) {
    let i = Math.floor(p);
    const f = p - i;
    let k = 0;
    while (k < this.q.length && i >= this.q[k].l.length) { i -= this.q[k].l.length; k++; }
    if (k >= this.q.length) return 0;
    const c = this.q[k];
    const a = (ch ? c.r : c.l)[i];
    let j = i + 1;
    let d = c;
    if (j >= c.l.length) { d = this.q[k + 1]; j = 0; }
    const b = d ? (ch ? d.r : d.l)[j] : a;
    return a + (b - a) * f;
  }

  process(inputs, outputs) {
    // A stopped player ends, so it neither runs on nor reports stale
    // state over the new one's.
    if (this.stopped) return false;
    const out = outputs[0];
    const n = out[0].length;
    const L = out[0];
    const R = out[1] || out[0];
    const head = this.q[0];
    if (!head) {
      L.fill(0);
      R.fill(0);
      if (this.playing) { this.underruns++; this.playing = false; this.hold = currentTime + 1; }
      this.err = 0;
      this.report();
      return true;
    }
    // err > 0: the next sample is due later than now (we are early).
    this.err = head.at + this.pos / sampleRate - currentTime;
    if (this.err > RESYNC || !this.playing && this.err > 0) {
      // Wait in silence until the first sample is due.
      const wait = Math.min(n, Math.round(this.err * sampleRate));
      L.fill(0, 0, wait);
      R.fill(0, 0, wait);
      if (wait >= n) { this.report(); return true; }
      if (this.playing) this.resyncs++;
      this.playing = true;
      this.render(L, R, wait, n, 1);
      this.report();
      return true;
    }
    if (this.err < -RESYNC || !this.playing && this.err < 0) {
      // Skip what is already too late. After an underrun, playout
      // resumes on schedule rather than behind it.
      this.pos += Math.round(-this.err * sampleRate);
      this.trim();
      if (this.playing) this.resyncs++;
      this.err = 0;
    }
    this.playing = true;
    // A proportional-integral controller: the integral learns the clock
    // drift, so the player ends up on schedule rather than a fixed
    // distance behind it.
    const dt = n / sampleRate;
    // Only small errors teach the drift; a late packet or an underrun
    // would wind the integral up.
    if (Math.abs(this.err) < 0.005 && currentTime > this.hold) this.integ = Math.max(-MAX_DRIFT / GAIN_I, Math.min(MAX_DRIFT / GAIN_I, this.integ + this.err * dt));
    this.ratio = 1 + Math.max(-MAX_STRETCH, Math.min(MAX_STRETCH, -this.err * GAIN)) - this.integ * GAIN_I;
    this.ratioAvg += 0.0005 * (this.ratio - this.ratioAvg);
    this.render(L, R, 0, n, this.ratio);
    this.report();
    return true;
  }

  render(L, R, from, n, ratio) {
    for (let i = from; i < n; i++) {
      if (!this.q.length) { L[i] = R[i] = 0; continue; }
      L[i] = this.sample(0, this.pos);
      R[i] = this.sample(1, this.pos);
      this.pos += ratio;
    }
    this.trim();
    const hit = this.clicks.scan(L, n);
    if (hit >= 0) this.port.postMessage({ click: currentTime + hit / sampleRate });
  }

  trim() {
    while (this.q.length && this.pos >= this.q[0].l.length) {
      this.pos -= this.q[0].l.length;
      this.q.shift();
    }
    if (!this.q.length) this.pos = 0;
  }

  report() {
    if (currentTime - this.lastReport < 0.25) return;
    this.lastReport = currentTime;
    this.port.postMessage({
      stats: true, at: currentTime, queued: this.queuedSamples() / sampleRate, err: this.err,
      ratio: this.ratio, ratioAvg: this.ratioAvg, underruns: this.underruns, resyncs: this.resyncs, playing: this.playing,
      peak: this.clicks.peak,
    });
    this.clicks.peak = 0;
  }
}

class Tap extends AudioWorkletProcessor {
  constructor() {
    super();
    this.clicks = new ClickDetector();
    this.lastReport = 0;
    this.empty = 0;
    this.port.onmessage = (e) => { if (e.data.stop) this.stopped = true; };
  }

  process(inputs, outputs) {
    if (this.stopped) return false;
    const inp = inputs[0];
    const out = outputs[0];
    for (let c = 0; c < out.length; c++) {
      const src = inp[c] || inp[0];
      if (src) out[c].set(src); else out[c].fill(0);
    }
    if (out[0]) {
      const hit = this.clicks.scan(out[0], out[0].length);
      if (hit >= 0) this.port.postMessage({ click: currentTime + hit / sampleRate });
    }
    if (!inp.length) this.empty++;
    if (currentTime - this.lastReport >= 0.25) {
      this.lastReport = currentTime;
      this.port.postMessage({ stats: true, tap: true, at: currentTime, peak: this.clicks.peak, empty: this.empty });
      this.clicks.peak = 0;
    }
    return true;
  }
}

registerProcessor("blikvmd-player", Player);
registerProcessor("blikvmd-tap", Tap);
