"use strict";

const $ = (id) => document.getElementById(id);
let loggedIn = false;
let ws = null;
let wsRetry = 0;
let status = null;
let relMode = false;

async function api(method, path, body) {
  const opt = { method, headers: {}, credentials: "same-origin" };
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
  if (!r.ok) {
    const err = new Error((data && data.error) || r.statusText);
    err.data = data;
    throw err;
  }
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
  touchAppShown();
}

function stopAll() {
  stopVideo();
  if (typeof blikvmdAudio !== "undefined") blikvmdAudio.stop();
  clearTimeout(wsTimer);
  if (ws) { ws.onclose = null; ws.close(); ws = null; }
  setConnState(true);
}

$("login-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  $("login-error").textContent = "";
  try {
    const d = await api("POST", "/api/login", { user: $("login-user").value, password: $("login-pass").value });
    loggedIn = true;
    showApp();
  } catch (err) {
    $("login-error").textContent = err.message;
  }
});

$("btn-logout").addEventListener("click", async () => {
  try { await api("POST", "/api/logout"); } catch (_) { /* ignore */ }
  loggedIn = false;
  showLogin();
});

/* Video */

// The video path has three parts:
//  - a source reads the stream and hands encoded frames to the player as
//    { decode: () => Promise<ImageBitmap|VideoFrame>, capMs } (capMs is the
//    board's capture time in Unix ms, or null): mjpegSource and
//    webcodecsSource. webrtcSource plays into a <video> element instead and
//    records its own latency samples.
//  - the renderer decodes the newest frame, draws it on the canvas and
//    records the capture-to-display latency.
//  - the player starts the source, watches for stalls and reconnects with
//    backoff. To change the stream it starts the new one next to the old
//    one and stops the old one when the new one shows its first frame.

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
    const closeDec = () => { try { dec.close(); } catch (_) { /* closed */ } };
    const result = dec.decode().then((r) => r.image).finally(closeDec);
    result.catch(() => {});
    return {
      push(piece) { ctrl.enqueue(piece); },
      end() { ctrl.close(); return result; },
      cancel() { try { ctrl.error(new Error("cancelled")); } catch (_) { /* closed */ } closeDec(); },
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

/* H.264 */

// The H.264 sources use /api/video/ws (see the README). Each frame arrives
// as two binary messages, the header and the data; the client reports when
// each arrived ("fb" every 100 ms), which the server's link estimate uses.
const H264_HEADER = 40;
const h264 = { presets: null, profile: null, stats: null, socks: new Set(), webrtc: true };

function store(k, v) { try { localStorage.setItem(k, v); } catch (_) { /* no storage */ } }
function load(k) { try { return localStorage.getItem(k); } catch (_) { return null; } }

function videoWSURL() {
  return (location.protocol === "https:" ? "wss://" : "ws://") + location.host + "/api/video/ws";
}

function wantPreset() { return load("h264-preset") || ""; }

function fillPresets(presets, def) {
  h264.presets = presets;
  store("h264-presets", JSON.stringify({ presets, def }));
  const sel = $("video-preset");
  const cur = wantPreset() || def;
  sel.replaceChildren();
  const names = Object.keys(presets).sort((a, b) => presets[a] - presets[b]);
  for (const n of names) {
    const o = document.createElement("option");
    o.value = n;
    o.textContent = `${n} (up to ${(presets[n] / 1e6).toFixed(0)} Mbit/s)`;
    sel.append(o);
  }
  sel.value = names.includes(cur) ? cur : def;
}

// h264Socket opens the video socket and calls handlers.text(m) for JSON
// messages and handlers.binary(data, now) for frames. It resolves when the
// socket closes after an abort and rejects on any other close. The
// stream's own link report goes to stream.link.
function h264Socket(signal, handlers, stream) {
  return new Promise((resolve, reject) => {
    const sock = new WebSocket(videoWSURL());
    sock.binaryType = "arraybuffer";
    h264.socks.add(sock);
    let done = false;
    const finish = (err) => {
      if (done) return;
      done = true;
      h264.socks.delete(sock);
      sock.onmessage = sock.onclose = null;
      try { sock.close(); } catch (_) { /* closed */ }
      handlers.close();
      if (err && !signal.aborted) reject(err); else resolve();
    };
    signal.addEventListener("abort", () => finish());
    sock.onmessage = (ev) => {
      const now = performance.now();
      if (typeof ev.data !== "string") { handlers.binary(ev.data, now); return; }
      let m;
      try { m = JSON.parse(ev.data); } catch (_) { return; }
      if (m.t === "hello") {
        stream.hello = true;
        fillPresets(m.presets || {}, m.preset);
        h264.profile = m.profile;
        h264.webrtc = m.webrtc;
      }
      if (m.t === "stats") {
        h264.stats = m.h264;
        stream.link = m.link || null;
      }
      if (m.t === "error") { finish(new Error(m.error)); return; }
      try { handlers.text(m, sock); } catch (e) { finish(e); }
    };
    sock.onclose = () => finish(new Error("The video connection closed."));
    handlers.fail = finish;
  });
}

function sendJSON(sock, m) { if (sock && sock.readyState === WebSocket.OPEN) sock.send(JSON.stringify(m)); }

const toUs = (t) => Math.round((performance.timeOrigin + t) * 1000);

const webcodecsSource = {
  name: "webcodecs",
  async start(signal, onFrame, stream) {
    if (typeof VideoDecoder === "undefined" || typeof EncodedVideoChunk === "undefined") {
      throw new Error("This browser has no WebCodecs.");
    }
    let dec = null;
    let codec = null;
    let waitKey = true;
    let hdr = null;
    let fb = [];
    let sk = null;
    const meta = new Map();
    const timer = setInterval(() => {
      if (fb.length && sk) { sendJSON(sk, { t: "fb", f: fb }); fb = []; }
    }, 100);
    const closeDecoder = () => {
      if (dec && dec.state !== "closed") dec.close();
      dec = null;
    };
    const newDecoder = (sock) => {
      closeDecoder();
      waitKey = true;
      const d = new VideoDecoder({
        output: (frame) => {
          const t = meta.get(frame.timestamp);
          meta.delete(frame.timestamp);
          if (!t) { frame.close(); return; }
          onFrame({ result: Promise.resolve(frame), cancel: () => frame.close(), capMs: t.capMs, t });
        },
        error: () => {
          if (dec === d) dec = null;
          waitKey = true;
          sendJSON(sock, { t: "keyframe" });
        },
      });
      d.configure({ codec, optimizeForLatency: true });
      dec = d;
    };
    const handlers = {
      text(m, sock) {
        sk = sock;
        if (m.t === "hello") sendJSON(sock, { t: "webcodecs", preset: wantPreset() || m.preset });
        if (m.t === "config" && videoChoice.codec === m.codec && videoChoice.webcodecs === true) {
          codec = m.codec;
          newDecoder(sock);
        } else if (m.t === "config") {
          codec = null;
          closeDecoder();
          webcodecsPlays(m.codec).then((ok) => {
            if (signal.aborted) return;
            if (!ok) { handlers.fail(new Error(`This browser cannot decode ${m.codec} with WebCodecs.`)); return; }
            codec = m.codec;
            newDecoder(sock);
            sendJSON(sock, { t: "keyframe" });
          });
        }
      },
      binary(data, now) {
        if (!hdr) {
          if (data.byteLength !== H264_HEADER) throw new Error("bad H.264 frame header");
          hdr = { v: new DataView(data), at: now };
          return;
        }
        const v = hdr.v;
        const first = hdr.at;
        hdr = null;
        const seq = v.getUint32(4);
        fb.push([seq, toUs(first), toUs(now)]);
        const key = (v.getUint8(1) & 1) === 1;
        if (!dec && codec && key) newDecoder(sk);
        if (!dec || dec.state !== "configured") return;
        if (waitKey && !key) return;
        if (dec.decodeQueueSize > 8) {
          waitKey = true;
          sendJSON(sk, { t: "keyframe" });
          return;
        }
        if (key) waitKey = false;
        const ms = (off) => { const x = Number(v.getBigInt64(off)); return x ? x / 1000 : null; };
        const cap = Number(v.getBigInt64(8));
        meta.set(cap, {
          capMs: cap / 1000, deq: ms(24), enc: ms(32), send: ms(16),
          first, last: now, decStart: now, size: data.byteLength, mode: "h264",
        });
        while (meta.size > 60) meta.delete(meta.keys().next().value);
        dec.decode(new EncodedVideoChunk({ type: key ? "key" : "delta", timestamp: cap, data }));
      },
      close() {
        clearInterval(timer);
        closeDecoder();
        meta.clear();
      },
    };
    const run = h264Socket(signal, handlers, stream);
    const origBinary = handlers.binary;
    handlers.binary = (data, now) => {
      try { origBinary(data, now); } catch (e) { handlers.fail(e); }
    };
    await run;
  },
};

// webrtcSource plays the track in the <video> element, which is shown
// instead of the canvas. The RTP timestamp of each frame is its capture
// time at 90 kHz in the server clock, so requestVideoFrameCallback gives
// the capture-to-display latency.
const rtcVideo = $("rtc-video");

// rtpCaptureMs returns the capture time (server clock, ms) of a frame from
// its 32-bit RTP timestamp: the value nearest to serverNowMs, which may lie
// slightly after it when the clock offset is a little off.
function rtpCaptureMs(rtp, serverNowMs) {
  const now = Math.floor(serverNowMs * 90);
  let diff = (((now - rtp) % 4294967296) + 4294967296) % 4294967296;
  if (diff > 2147483648) diff -= 4294967296;
  return (now - diff) / 90;
}

function preferH264(tr, profile) {
  if (!tr.setCodecPreferences || typeof RTCRtpReceiver === "undefined" || !RTCRtpReceiver.getCapabilities) return;
  const caps = RTCRtpReceiver.getCapabilities("video");
  if (!caps) return;
  const want = profile === "baseline" ? "42e0" : "4d00";
  const h = caps.codecs.filter((c) => c.mimeType.toLowerCase() === "video/h264" && /packetization-mode=1/.test(c.sdpFmtpLine || ""));
  const best = h.filter((c) => new RegExp("profile-level-id=" + want, "i").test(c.sdpFmtpLine || ""));
  const rest = caps.codecs.filter((c) => !/video\/(h264|rtx|red|ulpfec|flexfec)/i.test(c.mimeType));
  const rtx = caps.codecs.filter((c) => /video\/rtx/i.test(c.mimeType));
  if (best.length) {
    try { tr.setCodecPreferences([...best, ...h.filter((c) => !best.includes(c)), ...rtx, ...rest]); } catch (_) { /* keep defaults */ }
  }
}

const webrtcSource = {
  name: "webrtc",
  async start(signal, _onFrame, stream) {
    if (typeof RTCPeerConnection === "undefined") throw new Error("This browser has no WebRTC.");
    const pc = new RTCPeerConnection({ iceServers: [] });
    const tr = pc.addTransceiver("video", { direction: "recvonly" });
    // Ask for the smallest jitter buffer: on a LAN the picture should be
    // shown as soon as it is decoded.
    const lowDelay = (r) => {
      if ("jitterBufferTarget" in r) r.jitterBufferTarget = 0;
      if ("playoutDelayHint" in r) r.playoutDelayHint = 0;
    };
    lowDelay(tr.receiver);
    let offered = false;
    const early = [];
    let cb = 0;
    const draw = (now, md) => {
      if (signal.aborted) return;
      cb = rtcVideo.requestVideoFrameCallback(draw);
      player.shown(stream);
      if (player.active !== stream) return;
      if (md.rtpTimestamp === undefined || clock.offset === null) return;
      const b = (t) => performance.timeOrigin + t + clock.offset;
      const capMs = rtpCaptureMs(md.rtpTimestamp, b(now));
      const recv = md.receiveTime !== undefined ? md.receiveTime : null;
      latSamples.push({
        at: performance.now(), mode: "webrtc", size: null,
        ms: b(md.expectedDisplayTime) - capMs,
        received: recv !== null ? b(recv) - capMs : null,
        decoded: recv !== null ? md.presentationTime - recv : null,
        shown: md.expectedDisplayTime - md.presentationTime,
      });
    };
    const handlers = {
      async text(m, sock) {
        if (m.t === "hello") {
          if (!m.webrtc) throw new Error("WebRTC is disabled on the server.");
          preferH264(tr, m.profile);
          pc.onicecandidate = (e) => {
            if (!e.candidate) return;
            const c = { t: "candidate", candidate: e.candidate.toJSON() };
            if (offered) sendJSON(sock, c); else early.push(c);
          };
          const audio = m.audio && typeof blikvmdAudio !== "undefined";
          if (audio) { atok = blikvmdAudio.rtcOffer(pc); asock = sock; }
          const offer = await pc.createOffer();
          if (audio) offer.sdp = blikvmdAudio.stereoSDP(offer.sdp);
          await pc.setLocalDescription(offer);
          sendJSON(sock, { t: "offer", sdp: pc.localDescription.sdp, preset: wantPreset() || m.preset });
          offered = true;
          for (const c of early.splice(0)) sendJSON(sock, c);
        }
        if (m.t === "answer") {
          const sdp = typeof blikvmdAudio !== "undefined" ? blikvmdAudio.stereoSDP(m.sdp) : m.sdp;
          await pc.setRemoteDescription({ type: "answer", sdp });
        }
        if (m.t === "stats" && m.audio_clock && atok) blikvmdAudio.rtcClock(atok, m.audio_clock);
        if (m.t === "closed") handlers.fail(new Error(m.error || "The WebRTC session ended."));
      },
      binary() {},
      close() {
        if (cb && rtcVideo.cancelVideoFrameCallback) rtcVideo.cancelVideoFrameCallback(cb);
        if (atok) blikvmdAudio.rtcClosed(atok);
        pc.close();
        if (rtcVideo.srcObject === ms) {
          rtcVideo.srcObject = null;
          rtcVideo.hidden = true;
          rtcVideo.classList.remove("pending");
          video.hidden = false;
        }
      },
    };
    let ms = null;
    let atok = null;
    let asock = null;
    pc.ontrack = (e) => {
      if (e.track.kind === "audio") {
        if (atok) blikvmdAudio.rtcTrack(atok, e, asock);
        return;
      }
      lowDelay(e.receiver);
      ms = e.streams[0] || new MediaStream([e.track]);
      rtcVideo.srcObject = ms;
      // Until its first frame the element stays transparent over the
      // canvas, which keeps the old picture (see player.promote).
      rtcVideo.classList.toggle("pending", player.active !== stream);
      rtcVideo.hidden = false;
      rtcVideo.play().catch(() => {});
      if (rtcVideo.requestVideoFrameCallback) cb = rtcVideo.requestVideoFrameCallback(draw);
      else player.shown(stream);
    };
    pc.onconnectionstatechange = () => {
      if (pc.connectionState === "failed") handlers.fail(new Error("The WebRTC connection failed."));
    };
    const run = h264Socket(signal, handlers, stream);
    const origText = handlers.text;
    handlers.text = (m, sock) => { origText(m, sock).catch((e) => handlers.fail(e)); };
    await run;
  },
};

const SOURCES = { mjpeg: mjpegSource, webcodecs: webcodecsSource, webrtc: webrtcSource };

// The renderer decodes frames in parallel and draws only a frame newer than
// the one on the canvas, so a slow decode never holds back the next frame.
// It draws frames of the active stream, and the first frame of the pending
// stream, which makes that stream the active one.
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
    if ((f.stream !== player.active && f.stream !== player.pending) || f.seq <= this.drawn) {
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
    player.shown(f.stream);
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
          encode: t.enc !== undefined && t.enc !== null && t.deq !== null ? t.enc - t.deq : null,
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
  // clear cancels the frames in flight, of one stream or of all.
  clear(stream) {
    this.inflight = this.inflight.filter((f) => {
      if (stream && f.stream !== stream) return true;
      f.cancel();
      return false;
    });
  },
};

// STALL_MS must stay well above the server's keepalive (one frame a second
// even when the picture does not change). A pending stream that shows no
// frame in SWAP_MS is given up and the old one stays.
const STALL_MS = 5000;
const SWAP_MS = 10000;

const player = {
  active: null,
  pending: null,
  timer: null,
  delay: 1000,
  running: false,
  msg(text) {
    $("video-msg").textContent = text;
    $("video-msg").hidden = !text;
  },
  // open starts a stream of the given kind ("mjpeg", "webcodecs" or
  // "webrtc"). onEnd runs when it fails or ends by itself. A stream that
  // reached the board (its socket got the hello) but fails before its
  // first frame marks its transport as failed (see videoChoice.failed), so
  // the next start picks another one. A stream that never reached the
  // board says nothing about the transport: the board or the network is
  // down, and the other transport would fail the same way.
  open(kind, onEnd) {
    const ctl = new AbortController();
    const st = { kind, ctl, started: performance.now(), lastFrame: performance.now(), firstAt: 0, link: null, log: [] };
    const onFrame = (f) => {
      f.stream = st;
      if (kind === "mjpeg") videoChoice.noteMJPEG(st, f.t);
      renderer.push(f);
    };
    SOURCES[kind].start(ctl.signal, onFrame, st).then(
      () => { if (!ctl.signal.aborted) onEnd(st, new Error("The video stream ended.")); },
      (err) => { if (!ctl.signal.aborted) onEnd(st, err); });
    return st;
  },
  close(st) {
    if (!st) return;
    st.ctl.abort();
    renderer.clear(st);
  },
  start(text) {
    this.stop();
    this.running = true;
    this.msg(text || "Connecting...");
    const kind = videoChoice.kind();
    this.active = this.open(kind, (st, err) => {
      if (st !== this.active) return;
      if (!st.firstAt && st.hello) videoChoice.failed(kind, err);
      this.retry("No video.");
    });
  },
  // swap starts a stream of kind next to the active one; the active one
  // stops when the new one shows its first frame.
  swap(kind) {
    if (!this.running || !this.active) { this.start(); return; }
    if (this.active.kind === kind) { this.close(this.pending); this.pending = null; return; }
    if (this.pending && this.pending.kind === kind) return;
    this.close(this.pending);
    const st = this.open(kind, (s, err) => {
      if (s === this.pending) this.dropPending(err);
      else if (s === this.active) this.retry("No video.");
    });
    this.pending = st;
    st.timeout = setTimeout(() => {
      if (this.pending === st) this.dropPending(new Error("The new stream showed no picture."));
    }, SWAP_MS);
  },
  dropPending(err) {
    const st = this.pending;
    this.pending = null;
    clearTimeout(st.timeout);
    this.close(st);
    if (st.hello) videoChoice.failed(st.kind, err);
  },
  promote() {
    const st = this.pending;
    clearTimeout(st.timeout);
    this.pending = null;
    const old = this.active;
    this.active = st;
    this.close(old);
    latSamples.length = 0;
    lastLatency = null;
  },
  stop() {
    this.running = false;
    clearTimeout(this.timer);
    if (this.pending) clearTimeout(this.pending.timeout);
    this.close(this.pending);
    this.close(this.active);
    this.pending = this.active = null;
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
  // shown is called after a stream put a frame on the screen.
  shown(st) {
    if (st === this.pending) this.promote();
    if (st !== this.active) return;
    const now = performance.now();
    if (!st.firstAt) {
      st.firstAt = now;
      reveal(st);
    }
    st.lastFrame = now;
    this.delay = 1000;
    if (!$("video-msg").hidden) this.msg("");
  },
  watch() {
    if (this.running && this.active && performance.now() - this.active.lastFrame > STALL_MS) {
      this.retry("Video stalled.");
    }
  },
};

// reveal shows the element a stream draws on: the <video> element for
// WebRTC, the canvas for the others.
function reveal(st) {
  if (st.kind === "webrtc") {
    rtcVideo.classList.remove("pending");
    rtcVideo.hidden = false;
    video.hidden = true;
  } else {
    video.hidden = false;
    rtcVideo.hidden = true;
  }
}

function activeKind() { return player.active ? player.active.kind : null; }

setInterval(() => player.watch(), 1000);

function startVideo() { player.start(); }
function stopVideo() { player.stop(); }

/* Video choice */

// The menu picks "auto", "sharp" (MJPEG, the capture unchanged) or "saver"
// (H.264, which follows the link). Auto decides with autoStep
// (videoauto.js) once a second. The H.264 transport is WebCodecs when the
// browser decodes the stream's codec with VideoDecoder, else WebRTC; the
// debug controls in the Info panel can force one.
const CHOICES = { auto: "Auto", sharp: "Sharpest picture", saver: "Save bandwidth" };
const FAIL_HOLD_MS = 5 * 60 * 1000;

// webcodecsPlays reports whether VideoDecoder can decode codec (the
// stream's avc1 string) and remembers the answer.
async function webcodecsPlays(codec) {
  let ok = false;
  if (typeof VideoDecoder !== "undefined" && typeof EncodedVideoChunk !== "undefined") {
    try { ok = !!(await VideoDecoder.isConfigSupported({ codec, optimizeForLatency: true })).supported; } catch (_) { ok = false; }
  }
  videoChoice.codec = codec;
  videoChoice.webcodecs = ok;
  store("h264-codec", codec);
  return ok;
}

const videoChoice = {
  st: autoInit(),
  codec: load("h264-codec"),
  webcodecs: typeof VideoDecoder === "undefined" ? false : null,
  failedAt: { webcodecs: null, webrtc: null },
  why: { webcodecs: "", webrtc: "" },
  floor: [],
  sample: null,
  choice() { const c = load("video-choice"); return CHOICES[c] ? c : "auto"; },
  forced() { const t = load("h264-transport"); return t === "webcodecs" || t === "webrtc" ? t : ""; },
  recentFail(kind) { const f = this.failedAt[kind]; return f !== null && performance.now() - f < FAIL_HOLD_MS; },
  usable(kind) {
    if (this.recentFail(kind)) return false;
    if (kind === "webcodecs") return this.webcodecs !== false;
    return typeof RTCPeerConnection !== "undefined" && h264.webrtc !== false;
  },
  // transport returns the H.264 transport to use, or null if none plays.
  transport() {
    const f = this.forced();
    if (f) return f;
    for (const k of ["webcodecs", "webrtc"]) if (this.usable(k)) return k;
    return null;
  },
  saverWhy() {
    if (!(status && status.video && status.video.h264)) return "the board sends no H.264 stream";
    const w = [];
    if (!this.usable("webcodecs")) {
      w.push(this.recentFail("webcodecs") ? `WebCodecs failed: ${this.why.webcodecs}` :
        typeof VideoDecoder === "undefined" ? "no WebCodecs" : `WebCodecs cannot decode ${this.codec || "the stream"}`);
    }
    if (!this.usable("webrtc")) {
      w.push(this.recentFail("webrtc") ? `WebRTC failed: ${this.why.webrtc}` :
        typeof RTCPeerConnection === "undefined" ? "no WebRTC" : "WebRTC is off on the board");
    }
    return w.join("; ");
  },
  playable() { return !!(status && status.video && status.video.h264) && this.transport() !== null; },
  // kind returns the stream to play: "mjpeg", "webcodecs" or "webrtc".
  kind() {
    const c = this.choice();
    const saver = c === "saver" || (c === "auto" && this.st.mode === "saver");
    if (!saver || !this.playable()) return "mjpeg";
    return this.transport();
  },
  failed(kind, err) {
    if (kind === "mjpeg") return;
    this.failedAt[kind] = performance.now();
    this.why[kind] = (err && err.message) || "it stopped";
  },
  // noteMJPEG records a received MJPEG frame: when its last byte came,
  // its size, the time from sent to last byte (needs the clock offset)
  // and from first to last byte.
  noteMJPEG(st, t) {
    st.log.push({
      at: t.last, size: t.size, xfer: t.last - t.first,
      net: clock.offset !== null && t.send !== null ? performance.timeOrigin + t.last + clock.offset - t.send : null,
    });
    while (st.log.length && st.log[0].at < t.last - 2000) st.log.shift();
  },
  measureMJPEG(a, now) {
    const w = a.log.filter((x) => x.at >= now - 1000);
    const out = { fps: now - a.started >= 1000 ? w.length : null, lag: null, rate: null };
    const net = median(w.map((x) => x.net));
    if (net !== null) {
      this.floor.push([now, net]);
      while (this.floor[0][0] < now - 30000) this.floor.shift();
      out.lag = net - Math.min(...this.floor.map((x) => x[1]));
    }
    const big = w.filter((x) => x.xfer >= 2);
    const ms = big.reduce((n, x) => n + x.xfer, 0);
    if (ms > 0) out.rate = (big.reduce((n, x) => n + x.size, 0) * 8) / (ms / 1000);
    return out;
  },
  tick() {
    const a = player.active;
    if (player.running && a && !document.hidden) {
      const now = performance.now();
      const v = (status && status.video) || {};
      const sv = v.stats || {};
      const mj = a.kind === "mjpeg" ? this.measureMJPEG(a, now) : { fps: null, lag: null, rate: null };
      const s = {
        t: now / 1000, ok: this.playable(), why: this.saverWhy(), age: a.firstAt ? (now - a.firstAt) / 1000 : 0,
        fps: mj.fps, sentFps: sv.running ? sv.sent_fps : null, lag: mj.lag,
        need: sv.sent_bitrate || null, link: a.kind !== "mjpeg" && a.link ? a.link.link_rate || 0 : 0,
        linkSent: a.kind !== "mjpeg" && a.link ? a.link.sent_rate || 0 : 0,
        probe: this.probeRate,
      };
      this.probeRate = null;
      this.sample = { ...s, rate: mj.rate };
      if (this.choice() === "auto") {
        this.st = autoStep(this.st, s);
        if (this.st.probeNow) this.probe(this.st.probeNow);
      }
      const want = this.kind();
      if (want !== a.kind && !(player.pending && player.pending.kind === want)) player.swap(want);
    }
    this.menu();
  },
  probeRate: null,
  probeN: 0,
  probes: [],
  // probe downloads one JPEG frame, or its first spec.bytes, and times it
  // from the first to the last byte, which tells whether the link carries
  // MJPEG frames fast enough (see autoStep). It aborts when the body
  // arrives slower than spec.minRate (reported as 0), so a slow link is
  // not blocked for long. With spec.warm a small download runs first on
  // the same connection, so the measured one does not start in TCP slow
  // start.
  async probe(spec) {
    const url = `/api/snapshot.jpg?probe=${++this.probeN}`;
    const ctl = new AbortController();
    let timer = 0;
    this.probes.push(performance.now());
    if (this.probes.length > 50) this.probes.shift();
    // A full resource timing buffer (250 entries) drops the probe's entry,
    // so clear it first.
    performance.clearResourceTimings();
    try {
      if (spec.warm) {
        const w = await fetch(`/api/snapshot.jpg?warm=${this.probeN}`, {
          credentials: "same-origin", cache: "no-store", headers: { Range: `bytes=0-${AUTO_CFG.probeSmall - 1}` },
        });
        await w.arrayBuffer();
      }
      const r = await fetch(url, {
        credentials: "same-origin", cache: "no-store", signal: ctl.signal,
        headers: spec.bytes ? { Range: `bytes=0-${spec.bytes - 1}` } : {},
      });
      if (!r.ok) return;
      const n = parseInt(r.headers.get("Content-Length") || "0", 10);
      if (n < 10000) return;
      timer = setTimeout(() => ctl.abort(), Math.max(20, (n * 8 * 1000) / spec.minRate));
      const got = (await r.arrayBuffer()).byteLength;
      const e = performance.getEntriesByName(new URL(url, location.href).href).pop();
      if (!e || !e.responseStart) return;
      this.probeRate = (got * 8) / (Math.max(1, e.responseEnd - e.responseStart) / 1000);
    } catch (_) {
      if (ctl.signal.aborted) this.probeRate = 0;
    } finally {
      clearTimeout(timer);
      performance.clearResourceTimings();
    }
  },
  menu() {
    const sel = $("video-mode");
    const c = this.choice();
    sel.value = c;
    const saving = this.st.mode === "saver" && this.playable();
    setText(sel.options[0], saving ? "Auto (saving bandwidth)" : "Auto (sharpest)");
    const no = status && !this.playable();
    setText(sel.options[2], no ? "Save bandwidth (not available here)" : CHOICES.saver);
    $("video-transport").value = this.forced();
  },
  debugRows() {
    const s = this.sample || {};
    const pend = player.pending ? `, switching to ${player.pending.kind}` : "";
    const rows = [
      ["menu", CHOICES[this.choice()]],
      ["playing", `${activeKind() || "nothing"}${pend}`],
      ["H.264 transport", `${this.transport() || "none"}${this.forced() ? " (forced)" : ""}`],
      ["WebCodecs", this.webcodecs === null ? `not checked yet${this.codec ? " (" + this.codec + ")" : ""}` : `${this.webcodecs ? "decodes" : "cannot decode"} ${this.codec || ""}`],
    ];
    if (this.saverWhy()) rows.push([`not usable: ${this.saverWhy()}`, "", "note"]);
    if (s.fps !== null && s.fps !== undefined) rows.push(["MJPEG frames arrived / sent", `${s.fps} / ${fmtF(s.sentFps, 0)} per s`]);
    if (s.lag !== null && s.lag !== undefined) rows.push(["MJPEG delay above normal", `${fmtF(s.lag, 0)} ms`]);
    if (s.rate) rows.push(["MJPEG measured link rate", fmtRate(s.rate)]);
    rows.push(["MJPEG needs now", fmtRate(s.need)], ["MJPEG needs (90th pct, 60 s)", fmtRate(autoPeak(this.st))]);
    if (s.link) rows.push(["H.264 measured link rate", fmtRate(s.link)]);
    if (this.choice() === "auto") rows.push([this.st.reason, "", "note"]);
    return rows;
  },
};

// setText changes the text of el only when it differs: every write is a
// mutation that makes the toolbar lay itself out again.
function setText(el, text) { if (el.textContent !== text) el.textContent = text; }

if (videoChoice.codec && typeof VideoDecoder !== "undefined") webcodecsPlays(videoChoice.codec);

(() => {
  try {
    const c = JSON.parse(load("h264-presets") || "null");
    if (c && c.presets) fillPresets(c.presets, c.def);
  } catch (_) { /* no cached presets */ }
})();

$("video-mode").addEventListener("change", () => {
  store("video-choice", $("video-mode").value);
  if (videoChoice.choice() === "auto") videoChoice.st = autoInit();
  videoChoice.menu();
  if (player.running) player.swap(videoChoice.kind());
  $("screen").focus();
});

$("video-transport").addEventListener("change", () => {
  store("h264-transport", $("video-transport").value);
  if (player.running && activeKind() !== "mjpeg") player.start();
});

$("video-preset").addEventListener("change", () => {
  const p = $("video-preset").value;
  if (!p) return;
  store("h264-preset", p);
  for (const sk of h264.socks) sendJSON(sk, { t: "preset", preset: p });
});

setInterval(() => videoChoice.tick(), 1000);
videoChoice.menu();

const STAGES = [
  ["device", "capture to read on the board"],
  ["encode", "read to H.264 encoded (H.264 only)"],
  ["server", "read to sent"],
  ["network", "sent to last byte here"],
  ["transfer", "first to last byte here"],
  ["queue", "waiting for the decoder"],
  ["decode", "decode after the last byte"],
  ["draw", "draw on the canvas"],
  ["display", "draw to shown"],
];

// WebRTC hides the transport inside the browser, so its breakdown has
// fewer stages.
const RTC_STAGES = [
  ["received", "capture to received here (board and network)"],
  ["decoded", "received to decoded (jitter buffer and decode)"],
  ["shown", "decoded to shown"],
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
  const rtc = w[w.length - 1].mode === "webrtc";
  const out = { total: median(w.map((s) => s.ms)), frames: w.length, kb: median(w.map((s) => s.size)) / 1024, rtc };
  for (const [k] of rtc ? RTC_STAGES : STAGES) out[k] = median(w.map((s) => s[k]));
  return out;
}

function fmtRate(bps) { return bps ? `${(bps / 1e6).toFixed(1)} Mbit/s` : "?"; }

const fmtF = (v, d = 1) => (v === null || v === undefined || !isFinite(v) ? "?" : v.toFixed(d));

// debugSections returns the debug overlay content as sections of rows
// [label, value, class]. The latency chip's tooltip uses the same rows.
function debugSections(br, l) {
  const out = [];
  const lat = [["capture to display", l && l.total !== null ? `${fmtF(l.total)} ms` : "?", "total"]];
  if (l) {
    for (const [k, label] of l.rtc ? RTC_STAGES : STAGES) {
      if (l[k] !== null && l[k] !== undefined) lat.push([label, `${fmtF(l[k])} ms`]);
    }
    lat.push(["frames in the last second", String(l.frames)]);
    if (!l.rtc) lat.push(["median frame size", `${l.kb ? l.kb.toFixed(0) : "?"} KB`], ["skipped by the renderer", String(renderer.skipped)]);
    if (activeKind() === "mjpeg") lat.push(["JPEG decoding", decodeMode === "incremental" ? "incremental" : "whole frame"]);
  }
  lat.push(["network round trip", clock.rtt !== null ? `${Math.round(clock.rtt)} ms` : "?"]);
  if (!br && l) lat.push(["no new frames; showing the last values", "", "note"]);
  out.push(["Latency (median over 1 s)", lat]);
  out.push(["Video choice", videoChoice.debugRows()]);
  const a = typeof blikvmdAudio !== "undefined" ? blikvmdAudio.debugSection() : null;
  if (a) out.push(a);
  const v = (status && status.video) || {};
  const st = v.stats || {};
  if (st.running) {
    out.push(["Capture", [
      ["captured", `${fmtF(st.captured_fps)} fps`],
      ["sent (MJPEG)", `${fmtF(st.sent_fps)} fps`],
      ["capture to read", `${fmtF(st.device_ms)} ms`],
      ["stale frames skipped", String(st.stale_skipped)],
      ["same frames dropped", String(st.dropped_same)],
    ]]);
  }
  const e = activeKind() && activeKind() !== "mjpeg" ? (h264.stats || v.h264) : null;
  if (e) {
    out.push(["H.264 encoder", [
      ["stream", `${e.codec || "?"} ${e.width || "?"}x${e.height || "?"}`],
      ["engine", e.engine || "?"],
      ["sent", `${fmtF(e.fps, 0)} fps, ${fmtRate(e.bitrate)}`],
      ["target", `${fmtRate(e.target)} (${e.limit || "?"})`],
      ["QP", String(e.qp)],
      ["read to frame done", `${fmtF(e.frame_ms)} ms`],
      ["waiting for the encoder", `${fmtF(e.wait_ms)} ms`],
      ["JPEG decode", `${fmtF(e.decode_ms)} ms`],
      ["encode per pass", `${fmtF(e.encode_ms)} ms`],
      ["frames", `${e.frames} (${e.idrs} IDR, ${e.skips} skip, ${e.retries} retried)`],
      ["viewer drops", String(e.viewer_drops)],
      ...(e.error ? [[`error: ${e.error}`, "", "note"]] : []),
    ]]);
    for (const k of e.links || []) {
      out.push([`Link (${k.transport})`, [
        ["estimate", fmtRate(k.estimate), "total"],
        ["ceiling", `${fmtRate(k.ceiling)} (${k.preset || "?"})`],
        ["measured link rate", fmtRate(k.link_rate)],
        ["sent", fmtRate(k.sent_rate)],
        ["queue", `${fmtF(k.queue_ms)} ms`],
        ["clock drift", `${fmtF(k.drift_ppm, 0)} ppm`],
        ["send per frame", `${fmtF(k.send_ms)} ms`],
        ["feedback", k.feedback ? "yes" : "no"],
        [k.reason, "", "note"],
      ]]);
    }
  }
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

// debugOverlay is on with ?debug in the URL or the Info panel toggle.
const debugURL = new URLSearchParams(location.search).has("debug");
function debugOn() { return debugURL || load("debug-overlay") === "1"; }

function renderDebug(sections) {
  const box = $("lat-debug");
  box.hidden = !debugOn();
  $("btn-debug").textContent = debugOn() ? "Hide debug overlay" : "Show debug overlay";
  $("btn-debug").disabled = debugURL;
  $("debug-video").hidden = !debugOn();
  if (box.hidden) return;
  const nodes = [];
  for (const [title, rows] of sections) {
    const sec = document.createElement("section");
    const h = document.createElement("h4");
    h.textContent = title;
    const t = document.createElement("table");
    for (const [k, val, cls] of rows) {
      const tr = t.insertRow();
      if (cls) tr.className = cls;
      const a = tr.insertCell();
      a.textContent = k;
      if (cls === "note") { a.colSpan = 2; continue; }
      tr.insertCell().textContent = val;
    }
    sec.append(h, t);
    nodes.push(sec);
  }
  box.replaceChildren(...nodes);
}

$("btn-debug").addEventListener("click", () => {
  store("debug-overlay", debugOn() ? "0" : "1");
  showLatency();
});

let lastLatency = null;

function fmtMs(v) { return v === null || v === undefined ? "?" : `${v.toFixed(1)} ms`; }

function showLatency() {
  const el = $("chip-latency");
  const br = latencyBreakdown();
  if (br) lastLatency = br;
  const l = lastLatency;
  el.textContent = l === null || l.total === null ? "-- ms" : `${Math.max(0, Math.round(l.total))} ms`;
  const sections = debugSections(br, l);
  el.title = sections.map(([title, rows]) => [title, ...rows.map(([k, v]) => (v ? `  ${k}: ${v}` : `  ${k}`))].join("\n")).join("\n");
  renderDebug(sections);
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
  const u = (location.protocol === "https:" ? "wss://" : "ws://") + location.host + "/api/ws";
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
      await api("GET", "/api/session");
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

const PART_NAMES = { usb: "USB", msd: "mass storage", atx: "ATX", screen: "screen", buttons: "buttons" };

function partName(p) { return PART_NAMES[p.name] || p.name; }

// applyStartup shows which hardware parts are still starting. The web UI
// answers before the USB gadget, ATX and the front screen are up.
function applyStartup(parts) {
  const starting = parts.filter((p) => p.state === "starting").map(partName);
  $("chip-start").hidden = !starting.length;
  $("chip-start").textContent = "starting: " + starting.join(", ");
}

function applyStatus(s) {
  status = s;
  applyStartup(s.startup || []);
  const starting = (name) => (s.startup || []).some((p) => p.name === name && p.state === "starting");
  const usb = s.hid.enabled ? (s.hid.usb || "?") : starting("usb") ? "starting" : "off";
  const bus = s.hid.bus;
  let usbText = "USB " + usb, usbOK = usb === "configured", usbBad = usb !== "configured";
  let usbTitle = "USB device state";
  if (bus) {
    if (bus.wake === "waking") {
      usbText = "waking host...";
      usbOK = usbBad = false;
    } else if (bus.host_asleep) {
      usbText = "host asleep";
      usbOK = usbBad = false;
      usbTitle = bus.remote_wakeup ? "The host suspended USB. A key press or click wakes it." : "The host suspended USB. Remote wakeup is off.";
    } else if (bus.stalled) {
      usbText = "USB host not reading";
      usbOK = false;
    }
    if (bus.wake === "failed" && (bus.host_asleep || bus.stalled)) {
      usbText += " (wake failed)";
      usbBad = true;
      usbTitle = bus.wake_error || usbTitle;
    }
  }
  $("chip-usb").textContent = usbText;
  $("chip-usb").title = usbTitle;
  chip("chip-usb", usbOK, usbBad);
  applyLEDs(s.hid.leds || {});
  $("btn-rel").hidden = !s.hid.relative;
  if (s.atx) {
    chip("chip-power", s.atx.power_led);
    chip("chip-hdd", s.atx.hdd_led);
    $("atx-power").textContent = s.atx.power_led ? "on" : "off";
    $("atx-hdd").textContent = s.atx.hdd_led ? "on" : "off";
    $("atx-mode").textContent = "Mode: " + s.atx.mode + (s.atx.busy ? " (pressing...)" : "") + (s.atx.error ? " - " + s.atx.error : "");
  } else {
    $("atx-mode").textContent = starting("atx") ? "ATX control is starting..." : "ATX control is disabled.";
  }
  $("chip-power").hidden = $("chip-hdd").hidden = !s.atx;
  const v = s.video || {};
  const st = v.stats || {};
  videoChoice.menu();
  const hs = activeKind() && activeKind() !== "mjpeg" ? v.h264 : null;
  $("chip-video").textContent = !v.enabled ? "video off" :
    hs ? (hs.running ? `${hs.fps.toFixed(0)} fps ${(hs.bitrate / 1e6).toFixed(1)} Mbit/s` : "video idle") :
      (st.running ? `${st.sent_fps.toFixed(0)} fps` : "video idle");
  chip("chip-video", false, v.enabled && st.error);
  if (st.error) $("chip-video").title = st.error;
  $("paste-state").textContent = s.hid.pasting ? "typing..." : s.hid.paste_error || "";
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
    ["Sent fps", st.running ? st.sent_fps.toFixed(1) : "idle"],
    ["Avg frame", fmtBytes(st.avg_frame_size)],
    ["Max frame", fmtBytes(st.max_frame_size)],
    ["Same frames dropped", st.dropped_same],
    ["Video error", st.error || "none"],
    ...(v.h264 && debugOn() ? [
      ["H.264", v.h264.running ? `${v.h264.width}x${v.h264.height}, ${v.h264.fps.toFixed(0)} fps, ${fmtRate(v.h264.bitrate)}, ${v.h264.viewers} viewer(s)` : "idle"],
      ["H.264 error", v.h264.error || "none"],
      ...(v.h264.links || []).map((l, i) => [`H.264 link ${i + 1}`, `${l.transport}: estimate ${fmtRate(l.estimate)}, up to ${fmtRate(l.ceiling)}`]),
    ] : []),
    ["USB", s.hid.enabled ? s.hid.usb : "disabled"],
    ...(s.startup || []).map((p) => ["Start: " + partName(p), p.state + (p.error ? " (" + p.error + ")" : "")]),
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
    if (name === "paste" && !$("panel-paste").hidden) loadPasteLayouts();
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

// macOS sends no keyup for keys released while Command is held, so when
// Command goes up the page releases every key that is still down except
// the modifiers, whose keyup macOS does send.
const macOS = /Mac|iPhone|iPad/.test(navigator.platform || "");

screenEl.addEventListener("keyup", (e) => {
  e.preventDefault();
  pressed.delete(e.code);
  send({ t: "k", c: e.code, d: false });
  if (macOS && (e.code === "MetaLeft" || e.code === "MetaRight") && !pressed.has("MetaLeft") && !pressed.has("MetaRight")) {
    for (const c of [...pressed]) {
      if (/^(Shift|Control|Alt|Meta)(Left|Right)$/.test(c)) continue;
      pressed.delete(c);
      send({ t: "k", c, d: false });
    }
  }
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

function sendCtrlAltDel() {
  for (const c of ["ControlLeft", "AltLeft", "Delete"]) send({ t: "k", c, d: true });
  setTimeout(() => {
    for (const c of ["Delete", "AltLeft", "ControlLeft"]) send({ t: "k", c, d: false });
  }, 100);
}

$("btn-cad").addEventListener("click", () => {
  sendCtrlAltDel();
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

// picRect returns the box r of the shown video element and the size w, h
// of the picture centered in it.
function picRect() {
  const canvas = rtcVideo.hidden || rtcVideo.classList.contains("pending");
  const el = canvas ? video : rtcVideo;
  const iw = canvas ? video.width : rtcVideo.videoWidth;
  const ih = canvas ? video.height : rtcVideo.videoHeight;
  const r = el.getBoundingClientRect();
  const nw = iw > 300 ? iw : (status && status.video.width) || 1920;
  const nh = ih > 150 ? ih : (status && status.video.height) || 1080;
  const scale = Math.min(r.width / nw, r.height / nh);
  return { r, w: nw * scale, h: nh * scale };
}

function absPos(e) {
  const { r, w, h } = picRect();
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
// A drag that ends outside the screen sends its mouseup to another element,
// or to the window when it ends outside the page, so the window listens
// too; otherwise the button stays held on the host.
window.addEventListener("mouseup", (e) => {
  if (screenEl.contains(e.target) || !(buttons & ~e.buttons & 0x1f)) return;
  buttons = e.buttons & 0x1f;
  flush();
  send(relMode ? { t: "r", dx: 0, dy: 0, b: buttons } : { t: "b", b: buttons });
});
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
  // On a touch screen the whole page goes fullscreen, so that its touch
  // controls stay on screen.
  await (touchUI() ? $("app") : screenEl).requestFullscreen();
  if (navigator.keyboard && navigator.keyboard.lock) {
    try { await navigator.keyboard.lock(); } catch (_) { /* not supported */ }
  }
  screenEl.focus();
});

/* Paste */

let pasteLayouts = null;

async function loadPasteLayouts() {
  if (pasteLayouts) return;
  try {
    pasteLayouts = await api("GET", "/api/hid/layouts");
  } catch (_) {
    return;
  }
  const sel = $("paste-layout");
  sel.textContent = "";
  for (const l of pasteLayouts.layouts) {
    const o = document.createElement("option");
    o.value = l.id;
    o.textContent = l.id === pasteLayouts.default ? l.name + " (default)" : l.name;
    sel.append(o);
  }
  const saved = load("paste-layout");
  sel.value = saved && pasteLayouts.layouts.some((l) => l.id === saved) ? saved : pasteLayouts.default;
}

function charName(c) {
  const cp = c.codePointAt(0).toString(16).toUpperCase().padStart(4, "0");
  return /^[\p{L}\p{N}\p{P}\p{S}]$/u.test(c) ? `${c} (U+${cp})` : `U+${cp}`;
}

async function paste(skip) {
  const text = $("paste-text").value;
  if (!text) return;
  $("paste-bad").hidden = true;
  const layout = $("paste-layout").value || undefined;
  try {
    const r = await api("POST", "/api/hid/paste", { text, layout, skip_unsupported: skip });
    $("paste-state").textContent = r.skipped.length ?
      `typing ${r.chars} characters without ${r.skipped.map(charName).join(", ")}...` :
      `typing ${r.chars} characters...`;
  } catch (err) {
    if (err.data && err.data.unsupported) {
      $("paste-bad-text").textContent = `${err.message}: ${err.data.unsupported.map(charName).join(", ")}. ` +
        "Choose the layout that the host uses, change the text, or type the rest without these characters.";
      $("paste-bad").hidden = false;
      $("paste-state").textContent = "";
    } else {
      $("paste-state").textContent = err.message;
    }
  }
}

$("paste-layout").addEventListener("change", () => {
  store("paste-layout", $("paste-layout").value);
  $("paste-bad").hidden = true;
});
$("paste-text").addEventListener("input", () => { $("paste-bad").hidden = true; });
$("paste-go").addEventListener("click", () => paste(false));
$("paste-skip").addEventListener("click", () => paste(true));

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

/* Top bar overflow */

const bar = document.querySelector(".bar");
const barActions = bar.querySelector(".actions");
const moreBox = $("more");
const moreBtn = $("btn-more");
const moreMenu = $("more-menu");
const barOrder = [...barActions.children];

/**
 * barItems lists the top bar controls, the one kept in the bar longest
 * first. The elements of one entry move together. The controls that do not
 * fit move, from the end of the list, into the More menu.
 */
const barItems = (() => {
  const groups = [
    ["#video-mode"],
    ["#btn-audio", "#audio-volume"],
    ["#btn-cad"],
    ['[data-panel="paste"]'],
    ['[data-panel="media"]'],
    ['[data-panel="power"]'],
    ["#btn-full"],
    ["#btn-release"],
    ["#btn-rel"],
    ['[data-panel="info"]'],
    ["#btn-touch-help"],
    ["#settings-open"],
    ["#btn-logout"],
  ].map((sels) => sels.map((s) => barActions.querySelector(s)).filter(Boolean)).filter((g) => g.length);
  const listed = new Set(groups.flat());
  for (const el of barOrder) if (!listed.has(el)) groups.push([el]);
  return groups;
})();

// barItemWidth holds the bar width of each item in the menu, measured when it
// left the bar; null means unknown, so the next layout tries it in the bar.
const barItemWidth = barItems.map(() => null);
let barInCount = barItems.length;
let barLayoutQueued = false;

function shownWidth(els, gap) {
  let w = 0;
  let n = 0;
  for (const el of els) {
    const r = el.getBoundingClientRect().width;
    if (r > 0) { w += r; n++; }
  }
  return n ? w + gap * (n - 1) : 0;
}

function actionsRoom() {
  const cs = getComputedStyle(barActions);
  return barActions.getBoundingClientRect().width - parseFloat(cs.paddingLeft) - parseFloat(cs.paddingRight);
}

function moveBarItem(i, toBar) {
  const parent = toBar ? barActions : moreMenu;
  for (const el of barItems[i]) {
    if (el.parentElement === parent) continue;
    const at = barOrder.indexOf(el);
    const before = [...parent.children].find((c) => barOrder.indexOf(c) > at) || null;
    parent.insertBefore(el, before);
  }
}

function menuHasShown(from) {
  return barItems.slice(from).some((g) => g.some((el) => !el.hidden));
}

function syncMore() {
  const show = menuHasShown(barInCount);
  if (!show) closeMore(false);
  moreBox.hidden = !show;
}

function layoutBar() {
  barLayoutQueued = false;
  if ($("app").classList.contains("compact")) {
    while (barInCount > 0) {
      barItemWidth[--barInCount] = null;
      moveBarItem(barInCount, false);
    }
    syncMore();
    return;
  }
  if (!barActions.getClientRects().length) return;
  const focused = document.activeElement;
  const gap = parseFloat(getComputedStyle(barActions).columnGap) || 0;
  const overfull = () => shownWidth(barActions.children, gap) > actionsRoom() + 0.5;
  syncMore();
  while (barInCount > 0 && overfull()) {
    const i = --barInCount;
    barItemWidth[i] = shownWidth(barItems[i], gap);
    moveBarItem(i, false);
    syncMore();
  }
  while (barInCount < barItems.length) {
    const i = barInCount;
    const known = barItemWidth[i];
    if (known) {
      const used = shownWidth(barActions.children, gap);
      let free = actionsRoom() - used - (used > 0 ? gap : 0);
      if (!moreBox.hidden && !menuHasShown(i + 1)) {
        free += moreBox.getBoundingClientRect().width + (parseFloat(getComputedStyle(bar).columnGap) || 0);
      }
      if (known > free + 0.5) break;
    }
    barInCount++;
    moveBarItem(i, true);
    syncMore();
    if (overfull()) {
      barInCount--;
      barItemWidth[i] = shownWidth(barItems[i], gap);
      moveBarItem(i, false);
      syncMore();
      break;
    }
  }
  if (focused && focused !== document.activeElement && focused.isConnected && focused.getClientRects().length) {
    focused.focus({ preventScroll: true });
  }
}

function queueBarLayout() {
  if (barLayoutQueued) return;
  barLayoutQueued = true;
  requestAnimationFrame(layoutBar);
}

new ResizeObserver(queueBarLayout).observe(bar);
new ResizeObserver(queueBarLayout).observe(bar.querySelector(".chips"));
barItems.forEach((g, i) => {
  const mo = new MutationObserver(() => {
    barItemWidth[i] = null;
    queueBarLayout();
  });
  for (const el of g) mo.observe(el, { attributes: true, attributeFilter: ["hidden"], childList: true, characterData: true, subtree: true });
});
if (document.fonts) document.fonts.ready.then(queueBarLayout);

function moreControls() {
  return [...moreMenu.querySelectorAll("button, select, input")].filter((el) => !el.disabled && el.getClientRects().length);
}

function openMore(focus) {
  moreMenu.hidden = false;
  moreBtn.setAttribute("aria-expanded", "true");
  moreBtn.classList.add("active");
  const list = moreControls();
  if (list.length) (focus === "last" ? list[list.length - 1] : list[0]).focus();
}

function closeMore(refocus) {
  if (moreMenu.hidden) return;
  const inside = moreMenu.contains(document.activeElement);
  moreMenu.hidden = true;
  moreBtn.setAttribute("aria-expanded", "false");
  moreBtn.classList.remove("active");
  if (refocus || inside) moreBtn.focus();
}

moreBtn.addEventListener("click", () => {
  if (moreMenu.hidden) openMore("first");
  else closeMore(false);
});

moreBtn.addEventListener("keydown", (e) => {
  if (e.key === "ArrowDown" || e.key === "ArrowUp") {
    e.preventDefault();
    openMore(e.key === "ArrowUp" ? "last" : "first");
  } else if (e.key === "Escape" && !moreMenu.hidden) {
    e.preventDefault();
    closeMore(true);
  }
});

moreMenu.addEventListener("keydown", (e) => {
  if (e.key === "Escape") {
    e.preventDefault();
    e.stopPropagation();
    closeMore(true);
    return;
  }
  // Selects and sliders use the arrow keys for their own value.
  if (e.target.matches("select, input")) return;
  const list = moreControls();
  const i = list.indexOf(e.target);
  let next = null;
  if (e.key === "ArrowDown") next = list[(i + 1) % list.length];
  else if (e.key === "ArrowUp") next = list[(i - 1 + list.length) % list.length];
  else if (e.key === "Home") next = list[0];
  else if (e.key === "End") next = list[list.length - 1];
  if (next) {
    e.preventDefault();
    next.focus();
  }
});

moreMenu.addEventListener("click", (e) => {
  const b = e.target.closest("button");
  if (b && b.id !== "btn-audio") closeMore(false);
});

moreBox.addEventListener("focusout", (e) => {
  if (e.relatedTarget && !moreBox.contains(e.relatedTarget)) closeMore(false);
});

document.addEventListener("pointerdown", (e) => {
  if (!moreMenu.hidden && !moreBox.contains(e.target)) closeMore(false);
}, true);

/* Start */

(async () => {
  try {
    if (await checkSetup()) return;
  } catch (_) { /* fall through to login */ }
  try {
    await api("GET", "/api/session");
    loggedIn = true;
    showApp();
  } catch (_) {
    showLogin();
  }
})();
