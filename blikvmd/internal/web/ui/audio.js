"use strict";

// HDMI audio. Off by default; the button turns it on (a click is needed
// anyway before a browser plays sound). In WebRTC mode the audio comes on
// the peer connection's Opus track; otherwise on /api/audio/ws, decoded
// with WebCodecs AudioDecoder (raw PCM where the browser has none) and
// played by an AudioWorklet that keeps the buffer at a target delay.
//
// The target delay is the capture-to-heard latency the page aims for:
// enough for the 99th percentile of the network delay of the last 10 s, but at most 40 ms above its median, and never less than the
// video's capture-to-display latency, so the sound does not lead the
// picture. The video is never delayed for the sound.

const AUDIO_HDR = 24;
const AUDIO_MIN_TARGET = 12;
const AUDIO_MARGIN = 3;
const AUDIO_FIRST = 10;
const AUDIO_MAX_TARGET = 400;
const AUDIO_RTC_MAX_JB = 100;
const AUDIO_JITTER_MAX = 40;
const audioTest = new URLSearchParams(location.search).has("audiotest");

const blikvmdAudio = {
  on: false,
  ctx: null,
  gain: null,
  player: null,
  ws: null,
  dec: null,
  format: "",
  transport: "",
  rtc: null,
  attached: null,
  target: 120,
  targetSet: false,
  lowSince: 0,
  decodeMs: 0,
  arrivals: new Map(),
  delays: [],
  stats: null,
  server: null,
  packets: 0,
  gaps: 0,
  errors: 0,
  clicks: [],
  rtcLatency: null,
  error: "",
  ctxReady: null,
  retryMs: 1000,
  retryTimer: 0,

  volume() {
    const v = Number(load("audio-volume"));
    return Number.isFinite(v) && load("audio-volume") !== null ? Math.min(1, Math.max(0, v)) : 0.8;
  },

  // ensureContext creates the AudioContext once; a second call while the
  // first one loads the worklet waits for it instead of making another.
  async ensureContext() {
    if (!this.ctxReady) {
      this.ctxReady = (async () => {
        const ctx = new AudioContext({ latencyHint: "interactive", sampleRate: 48000 });
        await ctx.audioWorklet.addModule("audio-worklet.js");
        this.gain = ctx.createGain();
        this.gain.gain.value = this.volume();
        this.gain.connect(ctx.destination);
        this.ctx = ctx;
      })();
      this.ctxReady.catch(() => { this.ctxReady = null; });
    }
    await this.ctxReady;
    if (this.ctx.state === "suspended") await this.ctx.resume();
  },

  async toggle() {
    if (this.on) { this.stop(); return; }
    this.on = true;
    this.error = "";
    this.render();
    try {
      await this.ensureContext();
      this.connect();
    } catch (e) {
      this.error = e.message || String(e);
      this.stop();
    }
  },

  stop() {
    this.on = false;
    clearTimeout(this.retryTimer);
    this.retryMs = 1000;
    this.disconnect();
    if (this.ctx && this.ctx.state === "running") this.ctx.suspend().catch(() => {});
    this.render();
  },

  // connect picks the transport: the WebRTC track when the WebRTC session
  // has one, else the audio socket.
  connect() {
    if (!this.on) return;
    const want = this.rtc && this.rtc.track ? "webrtc" : "ws";
    if (this.transport === want && (want === "ws" || this.attached === this.rtc)) return;
    this.disconnect();
    this.transport = want;
    if (want === "webrtc") this.startRTC(); else this.startWS();
    this.render();
  },

  disconnect() {
    if (this.transport === "ws") this.stopWS();
    if (this.transport === "webrtc") this.stopRTC();
    this.transport = "";
    this.delays = [];
    this.stats = null;
    this.rtcLatency = null;
    this.targetSet = false;
    this.decodeMs = 0;
    this.arrivals = new Map();
  },

  preset() { return wantPreset() === "low" ? "low" : ""; },

  // endNode stops a worklet node for good: its messages are ignored and
  // its processor returns false, so a stopped player cannot report its
  // stale state over the running one's.
  endNode(n) {
    n.port.onmessage = null;
    n.port.postMessage({ stop: true });
    n.disconnect();
  },

  /* Audio socket */

  startWS() {
    const sock = new WebSocket((location.protocol === "https:" ? "wss://" : "ws://") + location.host + "/api/audio/ws?csrf=" + encodeURIComponent(csrf));
    sock.binaryType = "arraybuffer";
    this.ws = sock;
    this.player = new AudioWorkletNode(this.ctx, "blikvmd-player", { numberOfInputs: 0, outputChannelCount: [2] });
    this.player.connect(this.gain);
    this.player.port.onmessage = (e) => this.fromWorklet(e.data);
    sock.onmessage = (ev) => {
      if (typeof ev.data !== "string") { this.packet(ev.data, performance.now()); return; }
      let m;
      try { m = JSON.parse(ev.data); } catch (_) { return; }
      if (m.t === "hello") this.hello(m, sock);
      if (m.t === "stats") this.server = m;
      if (m.t === "error") { this.error = m.error; this.render(); }
    };
    sock.onclose = () => {
      if (this.ws !== sock) return;
      this.stopWS();
      this.transport = "";
      if (!this.on) return;
      clearTimeout(this.retryTimer);
      this.retryTimer = setTimeout(() => this.connect(), this.retryMs);
      this.retryMs = Math.min(this.retryMs * 2, 30000);
    };
  },

  async hello(m, sock) {
    this.retryMs = 1000;
    let format = "pcm";
    if (m.formats.includes("opus") && typeof AudioDecoder !== "undefined") {
      try {
        const s = await AudioDecoder.isConfigSupported({ codec: "opus", sampleRate: m.rate, numberOfChannels: m.channels });
        if (s.supported) format = "opus";
      } catch (_) { /* no Opus decoder */ }
    }
    // The socket may have closed, or been replaced, while the check ran.
    if (this.ws !== sock) return;
    if (format === "opus") {
      this.dec = new AudioDecoder({
        output: (ad) => this.decoded(ad),
        error: (e) => { this.errors++; this.error = e.message; this.dec = null; },
      });
      this.dec.configure({ codec: "opus", sampleRate: m.rate, numberOfChannels: m.channels });
    }
    this.format = format;
    sock.send(JSON.stringify({ t: "start", format, preset: this.preset() }));
    this.render();
  },

  stopWS() {
    if (this.ws) {
      this.ws.onmessage = this.ws.onclose = null;
      try { this.ws.close(); } catch (_) { /* closed */ }
      this.ws = null;
    }
    if (this.dec) { try { this.dec.close(); } catch (_) { /* closed */ } this.dec = null; }
    if (this.player) { this.endNode(this.player); this.player = null; }
  },

  packet(buf, now) {
    if (buf.byteLength < AUDIO_HDR) return;
    const d = new DataView(buf);
    const gap = d.getUint8(1) & 1;
    const capUs = Number(d.getBigInt64(8));
    this.packets++;
    if (gap) this.gaps++;
    if (clock.offset !== null) {
      this.delays.push({ at: now, ms: performance.timeOrigin + now + clock.offset - capUs / 1000 });
      while (this.delays.length && this.delays[0].at < now - 10000) this.delays.shift();
    }
    const data = new Uint8Array(buf, AUDIO_HDR);
    if (this.format === "opus") {
      if (!this.dec) return;
      this.arrivals.set(capUs, now);
      this.dec.decode(new EncodedAudioChunk({ type: "key", timestamp: capUs, data }));
      return;
    }
    const s = new Int16Array(buf.slice(AUDIO_HDR));
    const n = s.length / 2;
    const l = new Float32Array(n);
    const r = new Float32Array(n);
    for (let i = 0; i < n; i++) { l[i] = s[2 * i] / 32768; r[i] = s[2 * i + 1] / 32768; }
    this.schedule(l, r, capUs / 1000);
  },

  decoded(ad) {
    const n = ad.numberOfFrames;
    const l = new Float32Array(n);
    const r = new Float32Array(n);
    ad.copyTo(l, { planeIndex: 0, format: "f32-planar" });
    ad.copyTo(r, { planeIndex: ad.numberOfChannels > 1 ? 1 : 0, format: "f32-planar" });
    const capMs = ad.timestamp / 1000;
    const arr = this.arrivals.get(ad.timestamp);
    if (arr !== undefined) {
      this.arrivals.delete(ad.timestamp);
      const d = performance.now() - arr;
      this.decodeMs = this.decodeMs ? this.decodeMs + 0.05 * (d - this.decodeMs) : d;
    }
    if (this.arrivals.size > 100) this.arrivals.clear();
    ad.close();
    this.schedule(l, r, capMs);
  },

  // serverToCtx maps server clock milliseconds to the AudioContext time at
  // which a sample rendered then is heard.
  serverToCtx(ms) {
    const ts = this.ctx.getOutputTimestamp();
    if (!ts.performanceTime) return this.ctx.currentTime + (this.ctx.outputLatency || this.ctx.baseLatency || 0) + 0.02;
    const perf = ms - clock.offset - performance.timeOrigin;
    return ts.contextTime + (perf - ts.performanceTime) / 1000;
  },

  ctxToServer(t) {
    const ts = this.ctx.getOutputTimestamp();
    return performance.timeOrigin + ts.performanceTime + (t - ts.contextTime) * 1000 + clock.offset;
  },

  schedule(l, r, capMs) {
    if (!this.player || clock.offset === null) return;
    // Start at the target: the first packets only measure the delay.
    if (!this.targetSet) {
      if (this.delays.length < AUDIO_FIRST) return;
      this.retarget(true);
      this.targetSet = true;
    }
    const at = this.serverToCtx(capMs + this.target);
    this.player.port.postMessage({ l, r, at }, [l.buffer, r.buffer]);
  },

  fromWorklet(m) {
    if (m.stats) { this.stats = m; return; }
    if (m.click !== undefined) this.click(this.ctxToServer(m.click));
  },

  // click records the capture-to-heard latency of a test click: the fake
  // source in the tests and the UI demo clicks at every whole second.
  click(serverMs) {
    if (!audioTest) return;
    const cap = Math.round(serverMs / 1000) * 1000;
    this.clicks.push({ at: performance.now(), ms: serverMs - cap, video: latencyMedian(), transport: this.transport, target: this.target });
    if (this.clicks.length > 600) this.clicks.shift();
  },

  // outputMs is the time from rendering a sample to hearing it: the
  // AudioContext's output latency plus one render quantum.
  outputMs() {
    if (!this.ctx) return 0;
    return ((this.ctx.outputLatency || 0) + (this.ctx.baseLatency || 0)) * 1000 + 128 / 48;
  },

  // retarget sets the target delay from the jitter and the video latency.
  retarget(now) {
    if (!this.on) return;
    const v = latencyMedian();
    if (this.transport === "ws" && this.delays.length >= AUDIO_FIRST) {
      const s = this.delays.map((x) => x.ms).sort((a, b) => a - b);
      const p50 = s[s.length >> 1];
      const p99 = s[Math.floor(s.length * 0.99)];
      const out = this.outputMs();
      // The 99th percentile, so one stall of the page does not raise the
      // delay for everyone; at most AUDIO_JITTER_MAX above the median, so
      // the delay stays bounded however bad the link gets (a late packet
      // is a short gap instead).
      const jit = Math.min(p99, p50 + AUDIO_JITTER_MAX);
      let t = Math.max(AUDIO_MIN_TARGET, jit + this.decodeMs + AUDIO_MARGIN) + out;
      if (v !== null) t = Math.max(t, Math.min(v, t + AUDIO_JITTER_MAX));
      t = Math.min(AUDIO_MAX_TARGET, t);
      // Raise at once; lower only when the lower target held for 5 s, so
      // the delay does not wobble.
      if (now === true || t > this.target + 1) { this.target = t; this.lowSince = 0; }
      else if (t < this.target - 3) {
        if (!this.lowSince) this.lowSince = performance.now();
        else if (performance.now() - this.lowSince > 5000) { this.target = t; this.lowSince = 0; }
      } else this.lowSince = 0;
    }
    if (this.transport === "webrtc") this.rtcRetarget(v);
  },

  /* WebRTC */

  // rtcOffer adds a receive-only audio transceiver to a WebRTC session
  // offer, from webrtcSource in app.js, and returns the session's handle
  // for rtcTrack, rtcClock and rtcClosed. Sessions overlap when the page
  // swaps streams: the newest one is used, and an older one closing does
  // not touch it.
  rtcOffer(pc) {
    const r = { pc, track: null, receiver: null, sock: null, el: null, src: null, tap: null, clock: null, leads: 0 };
    this.rtc = r;
    pc.addTransceiver("audio", { direction: "recvonly" });
    return r;
  },

  // stereoSDP asks for stereo Opus (RFC 7587); browsers decode mono
  // otherwise.
  stereoSDP(sdp) {
    const pts = [...sdp.matchAll(/a=rtpmap:(\d+) opus\/48000\/2/gi)].map((m) => m[1]);
    for (const pt of pts) {
      sdp = sdp.replace(new RegExp(`(a=fmtp:${pt} [^\\r\\n]*)`), (line) => (/stereo=1/.test(line) ? line : `${line};stereo=1;sprop-stereo=1`));
    }
    return sdp;
  },

  rtcTrack(r, ev, sock) {
    if (!r) return;
    r.track = ev.track;
    r.receiver = ev.receiver;
    r.sock = sock;
    if (r === this.rtc) this.connect();
  },

  // rtcClock takes the server's mapping of the audio track's RTP
  // timestamps to capture times (the video socket's stats).
  rtcClock(r, c) { if (r) r.clock = c; },

  rtcClosed(r) {
    if (!r) return;
    const was = r === this.attached;
    if (was) this.disconnect();
    if (r === this.rtc) this.rtc = null;
    if (was && this.on) this.connect();
  },

  startRTC() {
    const r = this.rtc;
    this.attached = r;
    sendJSON(r.sock, { t: "audio", on: true, preset: this.preset() });
    const stream = new MediaStream([r.track]);
    // Chrome only pulls a remote stream into Web Audio while a media
    // element plays it.
    r.el = new Audio();
    r.el.muted = true;
    r.el.srcObject = stream;
    r.el.play().catch(() => {});
    r.src = this.ctx.createMediaStreamSource(stream);
    r.tap = new AudioWorkletNode(this.ctx, "blikvmd-tap", { outputChannelCount: [2] });
    r.tap.port.onmessage = (e) => this.fromWorklet(e.data);
    r.src.connect(r.tap);
    r.tap.connect(this.gain);
    if ("jitterBufferTarget" in r.receiver) r.receiver.jitterBufferTarget = 0;
    r.leads = 0;
    this.format = "opus";
  },

  stopRTC() {
    const r = this.attached;
    this.attached = null;
    if (!r) return;
    sendJSON(r.sock, { t: "audio", on: false });
    if (r.src) r.src.disconnect();
    if (r.tap) this.endNode(r.tap);
    if (r.el) { r.el.srcObject = null; }
    r.src = r.tap = r.el = null;
  },

  // rtcRetarget estimates the WebRTC audio latency: the capture time of
  // the newest RTP timestamp played (from the server's mapping) against
  // its playout time, plus the output latency. When the sound leads the
  // picture for 3 s in a row, it raises the jitter buffer target by the
  // lead, never above AUDIO_RTC_MAX_JB; when it lags, the target falls
  // back. The browser's own jitter buffer does the rest.
  rtcRetarget(v) {
    const r = this.attached;
    if (!r || !r.receiver || !r.clock || clock.offset === null) return;
    const src = r.receiver.getSynchronizationSources ? r.receiver.getSynchronizationSources()[0] : null;
    if (!src || src.rtpTimestamp === undefined) return;
    const d = (src.rtpTimestamp - r.clock.rtp) | 0;
    const capMs = r.clock.capture_us / 1000 + d / 48;
    const out = this.outputMs();
    const lat = src.timestamp + clock.offset - capMs + out;
    if (!Number.isFinite(lat) || lat < 0 || lat > 5000) return;
    this.rtcLatency = lat;
    this.target = lat;
    if (!("jitterBufferTarget" in r.receiver) || v === null) return;
    const cur = r.receiver.jitterBufferTarget || 0;
    let want = cur;
    if (lat < v - 10) {
      r.leads++;
      if (r.leads >= 3) want = cur + (v - lat);
    } else {
      r.leads = 0;
      if (lat > v + 10) want = cur - (lat - v);
    }
    want = Math.max(0, Math.min(AUDIO_RTC_MAX_JB, want));
    if (Math.abs(want - cur) > 5) r.receiver.jitterBufferTarget = want;
  },

  /* UI */

  render() {
    const b = $("btn-audio");
    if (!b) return;
    const label = this.on ? "Turn audio off" : "Turn audio on";
    b.classList.toggle("active", this.on);
    b.setAttribute("aria-pressed", this.on ? "true" : "false");
    b.setAttribute("aria-label", label);
    b.querySelector(".audio-label").textContent = this.on ? "Audio on" : "Audio off";
    b.title = this.error ? `${label} (audio: ${this.error})` : label;
    $("audio-volume").hidden = !this.on;
  },

  debugSection() {
    if (!this.on) return null;
    const st = this.stats || {};
    const srv = (this.server && this.server.audio) || (status && status.audio) || {};
    const rows = [
      ["transport", `${this.transport || "?"} (${this.format || "?"})`],
      ["target capture to heard", `${fmtF(this.target)} ms`, "total"],
    ];
    if (this.transport === "ws") {
      rows.push(
        ["off schedule", st.playing === false ? "waiting for packets" : `${fmtF((st.err || 0) * 1000)} ms`],
        ["buffered", `${fmtF((st.queued || 0) * 1000)} ms`],
        ["clock drift", `${fmtF(((st.ratioAvg || 1) - 1) * 1e6, 0)} ppm`],
        ["underruns, resyncs", `${st.underruns || 0}, ${st.resyncs || 0}`],
        ["packets, gaps", `${this.packets}, ${this.gaps}`],
      );
    } else if (this.rtcLatency !== null) {
      rows.push(["estimated capture to heard", `${fmtF(this.rtcLatency)} ms`]);
    }
    rows.push(
      ["bit rate", srv.sent_rate ? `${(srv.sent_rate / 1000).toFixed(0)} kbit/s (target ${(srv.bitrate / 1000).toFixed(0)})` : "?"],
      ["capture to encoded", `${fmtF(srv.read_ms)} ms`],
      ["encode", `${fmtF(srv.encode_ms, 2)} ms`],
    );
    if (srv.gaps) rows.push(["capture overruns", String(srv.gaps)]);
    if (this.error) rows.push([`error: ${this.error}`, "", "note"]);
    return ["Audio", rows];
  },
};

$("btn-audio").addEventListener("click", () => blikvmdAudio.toggle());
$("audio-volume").value = String(Math.round(blikvmdAudio.volume() * 100));
$("audio-volume").addEventListener("input", (e) => {
  const v = Number(e.target.value) / 100;
  store("audio-volume", String(v));
  if (blikvmdAudio.gain) blikvmdAudio.gain.gain.value = v;
});
setInterval(() => blikvmdAudio.retarget(), 1000);
blikvmdAudio.render();
