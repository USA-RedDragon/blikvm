"use strict";

/**
 * The automatic video choice. "sharp" is the capture unchanged (MJPEG),
 * "saver" the H.264 stream that follows the link. autoStep is a pure
 * function: the UI calls it once a second with what it measured and keeps
 * the returned state.
 *
 * Down (sharp to saver): a second is "behind" when the picture arrives
 * later than usual (the delay from sent to last byte rises lagMs above its
 * floor, which means data waits in the network or the socket buffers) or
 * fewer frames arrive than the board sends. Switch when badNeeded of the
 * last windowS seconds were behind.
 *
 * Up (saver to sharp): the link must carry headroom times the MJPEG bit
 * rate (the 90th percentile of the last peakS seconds, reported by the
 * board even while no MJPEG viewer exists). Two measurements count: the
 * H.264 link estimate, which must stay above that for goodHoldS seconds,
 * or probesNeeded whole-frame probes in a row above it. The H.264 estimate
 * alone is not enough: small H.264 frames (a still or simple screen)
 * measure a link far below its rate. A probe is a JPEG download timed by
 * the browser from first to last byte. It shares the path with the H.264
 * frames, so probes are kept small and rare:
 *   - A round starts with a small probe (probeSmall bytes). It passes at
 *     half the needed rate (a short download over an idle connection
 *     reads low while TCP ramps up) and is aborted below a quarter.
 *   - After a pass, whole frames follow every probeFastS seconds, each
 *     right after a small warm-up download on the same connection. They
 *     pass at the needed rate and are aborted below half of it.
 *   - A failed probe ends the round and doubles the time to the next one
 *     (probeSlowS, up to probeMaxS), unless the H.264 link rate doubles
 *     after it, which starts a round at once.
 *   - No probe runs while the H.264 link rate is below probeGate times
 *     the needed rate and the stream sends at least half of that link
 *     rate (so the link rate is a real measurement, not one from tiny
 *     frames, which can read far too low).
 * No switch comes before the dwell time after the last one, and a return
 * that fails within failS doubles the dwell, until a return holds for
 * forgetS.
 */
const AUTO_CFG = {
  windowS: 8,
  badNeeded: 5,
  graceS: 3,
  lagMs: 250,
  fpsShare: 0.75,
  minFps: 6,
  dwellS: 20,
  goodHoldS: 10,
  headroom: 1.1,
  peakS: 60,
  failS: 90,
  forgetS: 600,
  maxBackoff: 16,
  probeSlowS: 10,
  probeFastS: 2,
  probeMaxS: 240,
  probesNeeded: 3,
  probeSmall: 65536,
  probeGate: 0.2,
};

/** autoInit returns the state for a new page: start sharp. */
function autoInit() {
  return { mode: "sharp", since: -Infinity, upAt: -Infinity, bad: [], need: [], good: 0, backoff: 1, probes: 0, probeFails: 0, probeKind: "", failLink: 0, lastProbe: -Infinity, lastProbeRate: 0, probeNow: null, reason: "starting with the sharpest picture" };
}

function fmtMbit(bps) { return `${(bps / 1e6).toFixed(1)} Mbit/s`; }

/**
 * autoPeak returns the 90th percentile of the MJPEG need in the state's
 * window. The link estimate it is compared with is already conservative
 * (74 to 88 Mbit/s on a 100 Mbit/s LAN), so the headroom is small.
 */
function autoPeak(st) {
  if (!st.need.length) return 0;
  const v = st.need.map((x) => x[1]).sort((a, b) => a - b);
  return v[Math.min(v.length - 1, Math.floor(0.9 * v.length))];
}

/**
 * autoStep takes the state and one sample and returns the next state; its
 * mode is the choice and its reason says why, in words for the debug panel.
 * Sample fields (null when unknown):
 *   t        seconds, any origin, increasing
 *   ok       the saver stream can play in this browser
 *   why      why it cannot, when ok is false
 *   age      seconds the current stream has shown frames (0 while none)
 *   fps      MJPEG frames that arrived in the last second
 *   sentFps  frames per second the board sends to MJPEG viewers
 *   lag      MJPEG sent-to-last-byte delay above its recent floor, ms
 *   need     bit/s the board sends to MJPEG viewers (sent_bitrate)
 *   link     measured link rate of the saver stream, bit/s (0 unknown)
 *   linkSent bit/s the saver stream sends
 *   probe    link rate measured by a probe that ended since the last
 *            sample, bit/s (0 for an aborted probe), or null
 * When the returned state has probeNow set, the UI starts a probe of
 * probeNow.bytes (0 for a whole frame), after a warm-up download of
 * probeSmall bytes when probeNow.warm is set, and aborts it when it runs
 * slower than probeNow.minRate bit/s.
 */
function autoStep(prev, s, cfg = AUTO_CFG) {
  const st = { ...prev, bad: prev.bad.slice(), need: prev.need.slice(), probeNow: null };
  if (s.need !== null && s.need !== undefined && s.need > 0) st.need.push([s.t, s.need]);
  while (st.need.length && st.need[0][0] <= s.t - cfg.peakS) st.need.shift();
  const peak = autoPeak(st);
  const set = (mode, reason) => {
    if (mode !== st.mode) {
      st.since = s.t;
      if (mode === "sharp") st.upAt = s.t;
      st.bad = [];
      st.good = 0;
      st.probes = 0;
      st.probeKind = "";
      st.lastProbeRate = 0;
    }
    st.mode = mode;
    st.reason = reason;
    return st;
  };

  if (!s.ok) {
    return set("sharp", `staying on the sharpest picture: the bandwidth saver cannot play here (${s.why || "not supported"})`);
  }

  if (st.mode === "sharp") {
    if (s.age < cfg.graceS) {
      st.reason = "sharpest picture: waiting for the stream to settle";
      return st;
    }
    const slow = s.sentFps !== null && s.fps !== null && s.sentFps >= cfg.minFps && s.fps < cfg.fpsShare * s.sentFps;
    const late = s.lag !== null && s.lag > cfg.lagMs;
    st.bad.push(slow || late);
    while (st.bad.length > cfg.windowS) st.bad.shift();
    const n = st.bad.filter(Boolean).length;
    const what = [];
    if (s.fps !== null && s.sentFps !== null) what.push(`${Math.round(s.fps)} of ${Math.round(s.sentFps)} frames arrived`);
    if (s.lag !== null) what.push(`delay ${Math.round(s.lag)} ms above normal`);
    if (n >= cfg.badNeeded) {
      const held = s.t - st.upAt;
      if (held < cfg.failS) st.backoff = Math.min(st.backoff * 2, cfg.maxBackoff);
      else if (held >= cfg.forgetS) st.backoff = 1;
      return set("saver", `saving bandwidth: the link fell behind the sharp picture in ${n} of the last ${st.bad.length} s (${what.join(", ")})`);
    }
    const data = what.join(", ") || "no data yet";
    st.reason = n ? `sharpest picture: the link fell behind in ${n} of the last ${st.bad.length} s, ${cfg.badNeeded} switch (${data})` :
      `sharpest picture: the link keeps up (${data})`;
    return st;
  }

  const dwell = cfg.dwellS * st.backoff;
  const want = cfg.headroom * peak;
  const fits = s.link > 0 && peak > 0 && s.link >= want;
  st.good = fits ? st.good + 1 : 0;
  if (s.probe !== null && s.probe !== undefined && st.probeKind) {
    st.lastProbeRate = s.probe;
    const small = st.probeKind === "small";
    const ok = peak > 0 && s.probe >= (small ? want / 2 : want);
    st.probes = ok && !small ? st.probes + 1 : 0;
    st.probeKind = ok ? "full" : "";
    st.probeFails = ok ? 0 : st.probeFails + 1;
    st.failLink = ok ? 0 : s.link;
  }
  const stay = s.t - st.since;
  const linkTxt = s.link > 0 ? fmtMbit(s.link) : "not measured";
  const probeTxt = st.lastProbeRate ? `, probe ${fmtMbit(st.lastProbeRate)}` : "";
  const needTxt = peak > 0 ? `${fmtMbit(peak)} needed, ${fmtMbit(want)} with headroom` : "need unknown";
  if (stay >= dwell && (st.good >= cfg.goodHoldS || st.probes >= cfg.probesNeeded)) {
    const how = st.good >= cfg.goodHoldS ? `the link (${linkTxt}) for ${st.good} s` : `${st.probes} probes in a row (last ${fmtMbit(st.lastProbeRate)})`;
    return set("sharp", `sharpest picture: ${how} carried the sharp picture (${fmtMbit(peak)}) with headroom`);
  }
  const full = st.probeKind === "full";
  const every = full ? cfg.probeFastS : Math.min(cfg.probeSlowS * st.backoff * 2 ** st.probeFails, cfg.probeMaxS);
  const tooSlow = s.link > 0 && (s.linkSent || 0) >= s.link / 2 && s.link < cfg.probeGate * want;
  const faster = st.failLink > 0 && s.link >= 2 * st.failLink && s.t - st.lastProbe >= cfg.probeSlowS;
  if (peak > 0 && !tooSlow && stay >= dwell - cfg.probeFastS * (cfg.probesNeeded + 1) && (s.t - st.lastProbe >= every || faster)) {
    st.probeNow = full ? { bytes: 0, warm: true, minRate: want / 2 } : { bytes: cfg.probeSmall, warm: false, minRate: want / 4 };
    st.probeKind = full ? "full" : "small";
    st.lastProbe = s.t;
  }
  let wait = "";
  if (fits || full) wait = "; the link looks fast enough, checking that it holds";
  else if (tooSlow) wait = "; the link is far too slow to try";
  else if (stay < dwell) wait = `; earliest return in ${Math.ceil(dwell - stay)} s`;
  st.reason = `saving bandwidth: link ${linkTxt}${probeTxt}, sharp picture ${needTxt}${wait}`;
  return st;
}

if (typeof module !== "undefined") module.exports = { AUTO_CFG, autoInit, autoStep, autoPeak };
