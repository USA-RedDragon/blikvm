package web

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/auth"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/bwe"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/clock"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264enc"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/rtc"
	"github.com/coder/websocket"
	"github.com/pion/webrtc/v4"
)

// H.264 video WebSocket protocol, GET /api/video/ws?csrf=<token>.
//
// Text messages are JSON objects with a type "t". Each frame from the
// server is two binary messages: a VideoHeaderLen-byte header, then the
// access unit as an Annex B byte stream (IDR frames start with SPS and
// PPS). The split lets the browser report when the first and the last
// bytes of a frame arrived, which gives the queue ahead of the frame and
// the link rate. Header fields, big endian; times are Unix microseconds
// in the server clock, 0 if unknown:
//
//	0  uint8  version, VideoFrameVersion
//	1  uint8  flags: VideoFlagKey (IDR), VideoFlagSkip (repeats the picture)
//	2  uint8  QP
//	3  uint8  zero
//	4  uint32 sequence number (low 32 bits)
//	8  int64  capture time
//	16 int64  send time
//	24 int64  time the frame was read from the capture device
//	32 int64  time the encoder finished the frame
const (
	VideoFrameVersion = 2
	VideoHeaderLen    = 40
	VideoFlagKey      = 1 << 0
	VideoFlagSkip     = 1 << 1
)

// AppendVideoHeader appends the binary frame header for au.
func AppendVideoHeader(b []byte, au *h264enc.AccessUnit, sent time.Time) []byte {
	var flags byte
	if au.Key {
		flags |= VideoFlagKey
	}
	if au.Skip {
		flags |= VideoFlagSkip
	}
	b = append(b, VideoFrameVersion, flags, byte(au.QP), 0)                //nolint:gosec // an H.264 QP is in [0,51]
	b = binary.BigEndian.AppendUint32(b, uint32(au.Seq))                   //nolint:gosec // the header carries the low 32 bits
	b = binary.BigEndian.AppendUint64(b, uint64(clock.Micros(au.Capture))) //nolint:gosec // an int64 field sent as its bits
	b = binary.BigEndian.AppendUint64(b, uint64(clock.Micros(sent)))       //nolint:gosec // an int64 field sent as its bits
	b = binary.BigEndian.AppendUint64(b, uint64(unixMicro(au.Dequeued)))   //nolint:gosec // an int64 field sent as its bits
	return binary.BigEndian.AppendUint64(b, uint64(unixMicro(au.Encoded))) //nolint:gosec // an int64 field sent as its bits
}

func unixMicro(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return clock.Micros(t)
}

type videoIn struct {
	T         string                   `json:"t"`
	F         [][3]int64               `json:"f"`
	Preset    string                   `json:"preset"`
	SDP       string                   `json:"sdp"`
	Candidate *webrtc.ICECandidateInit `json:"candidate"`
	ID        uint32                   `json:"id"`
	On        bool                     `json:"on"`
}

type videoConfigMsg struct {
	T      string `json:"t"`
	Format string `json:"format"`
	*h264enc.StreamConfig
}

// videoConn is one video WebSocket.
type videoConn struct {
	s      *Server
	c      *websocket.Conn
	cancel context.CancelFunc
	key    string

	mu      sync.Mutex
	viewer  *h264enc.Viewer
	rtc     *rtc.Session
	ceiling int
	preset  string

	est      *bwe.Controller
	flog     bwe.FrameLog
	sent     bwe.SentMeter
	lastFB   time.Time
	backlog  bool
	queue    time.Duration
	linkRate float64
	sentRate float64
	sendMs   float64
}

func (v *videoConn) send(ctx context.Context, msg any) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return v.c.Write(ctx, websocket.MessageText, b)
}

func (v *videoConn) fail(ctx context.Context, msg string) {
	_ = v.send(ctx, map[string]string{"t": keyError, keyError: msg})
}

// presetBitrate returns the preset name and its ceiling in bit/s.
func (s *Server) presetBitrate(name string) (string, int, bool) {
	if name == "" {
		name = s.d.H264Preset
	}
	b, ok := s.d.H264Presets[name]
	return name, b, ok
}

type linkMemory struct {
	bps int
	at  time.Time
}

// linkMemoryTTL is how long a viewer's last estimate is the start of its
// next session.
const linkMemoryTTL = 10 * time.Minute

// startRate is where a new session's estimate starts: the client's last
// estimate if recent, else the configured start rate, at most the ceiling.
func (s *Server) startRate(key string, ceiling int) int {
	start := s.d.H264StartBitrate
	if start <= 0 {
		start = ceiling
	}
	s.linkMu.Lock()
	if m, ok := s.linkMem[key]; ok && time.Since(m.at) < linkMemoryTTL {
		start = m.bps
	}
	s.linkMu.Unlock()
	return min(start, ceiling)
}

func (s *Server) rememberRate(key string, bps int) {
	s.linkMu.Lock()
	defer s.linkMu.Unlock()
	if s.linkMem == nil {
		s.linkMem = map[string]linkMemory{}
	}
	for k, m := range s.linkMem {
		if time.Since(m.at) > linkMemoryTTL {
			delete(s.linkMem, k)
		}
	}
	s.linkMem[key] = linkMemory{bps: bps, at: time.Now()}
}

func (s *Server) handleVideoWS(w http.ResponseWriter, r *http.Request) {
	if s.d.H264 == nil {
		writeErr(w, http.StatusNotFound, "H.264 video is disabled")
		return
	}
	sess := sessionFrom(r)
	if !sameOrigin(r) || !sess.CheckCSRF(r.URL.Query().Get(keyCSRF)) {
		writeErr(w, http.StatusForbidden, "CSRF check failed")
		return
	}
	setSendBuffer(r.Context().Value(connKey{}), StreamSendBuffer)
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = c.CloseNow() }()
	c.SetReadLimit(64 << 10)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	v := &videoConn{s: s, c: c, cancel: cancel, key: clientIP(r) + "|" + sess.User}
	defer v.stop()
	s.d.Log.Info("video websocket connected", "ip", clientIP(r), "user", sess.User)
	defer s.d.Log.Info("video websocket closed", "ip", clientIP(r))

	presets := map[string]int{}
	for k, b := range s.d.H264Presets {
		presets[k] = b
	}
	profile := s.d.H264.Profile()
	if profile == "" {
		profile = s.d.H264Profile
	}
	if profile == "" {
		profile = "main"
	}
	if err := v.send(ctx, map[string]any{"t": "hello", "presets": presets, keyPreset: s.d.H264Preset,
		"profile": profile, "webrtc": s.d.RTC != nil, keyAudio: s.d.Audio != nil, "header_len": VideoHeaderLen}); err != nil {
		return
	}
	go v.housekeeping(ctx, r, sess)
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		if !s.sessionStillValid(ctx, r, sess) {
			_ = c.Close(websocket.StatusPolicyViolation, "session expired")
			return
		}
		var m videoIn
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		if !v.handle(ctx, m) {
			return
		}
	}
}

func (s *Server) sessionStillValid(ctx context.Context, r *http.Request, sess *auth.Session) bool {
	cur, ok := s.d.Sessions.Get(cookieValue(r))
	return ok && cur == sess && s.credValid(ctx, sess)
}

// housekeeping sends statistics every second and ends the connection when
// the login session ends, also for a viewer that never sends anything.
func (v *videoConn) housekeeping(ctx context.Context, r *http.Request, sess *auth.Session) {
	defer v.cancel()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	n := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		n++
		if n%5 == 0 && !v.s.sessionStillValid(ctx, r, sess) {
			_ = v.c.Close(websocket.StatusPolicyViolation, "session expired")
			return
		}
		hub := v.s.d.H264
		v.mu.Lock()
		rs := v.rtc
		if rs != nil {
			hub = rs.Hub()
		}
		v.mu.Unlock()
		msg := map[string]any{"t": "stats", "h264": hub.Stats()}
		if rs != nil {
			if ck, ok := rs.AudioClock(); ok {
				msg["audio_clock"] = ck
			}
		}
		if l, ok := v.link(); ok {
			msg["link"] = l
		}
		if v.send(ctx, msg) != nil {
			return
		}
	}
}

// link returns the link report of this connection's own stream.
func (v *videoConn) link() (h264enc.LinkStats, bool) {
	v.mu.Lock()
	vw, sess := v.viewer, v.rtc
	v.mu.Unlock()
	if vw != nil {
		return vw.Link()
	}
	if sess != nil {
		return sess.Link()
	}
	return h264enc.LinkStats{}, false
}

func (v *videoConn) stop() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.viewer != nil {
		v.viewer.Close()
	}
	if v.rtc != nil {
		v.rtc.Close()
	}
}

func (v *videoConn) started() bool { return v.viewer != nil || v.rtc != nil }

func (v *videoConn) handle(ctx context.Context, m videoIn) bool {
	switch m.T {
	case msgPing:
		return v.send(ctx, map[string]any{"t": msgPong, "id": m.ID, keyServerUS: clock.NowMicros()}) == nil
	case transportWebCodecs:
		name, b, ok := v.s.presetBitrate(m.Preset)
		if !ok {
			v.fail(ctx, "unknown preset")
			return true
		}
		v.mu.Lock()
		if v.started() {
			v.mu.Unlock()
			v.fail(ctx, "already streaming")
			return true
		}
		vw, err := v.s.d.H264.Join(b)
		if err != nil {
			v.mu.Unlock()
			v.fail(ctx, err.Error())
			return true
		}
		opt := v.s.d.H264.Options()
		v.est = bwe.New(bwe.MeasuredConfig(v.s.startRate(v.key, b), opt.MinBitrate, b, bwe.FrameShare(v.s.d.H264FrameTransfer, opt.FPS)))
		vw.SetLimit(v.est.Estimate())
		v.viewer, v.ceiling, v.preset = vw, b, name
		v.sent = bwe.SentMeter{}
		v.mu.Unlock()
		go v.pump(ctx, vw)
		return v.send(ctx, map[string]any{"t": "started", "transport": transportWebCodecs, keyPreset: name}) == nil
	case "offer":
		return v.offer(ctx, m)
	case "fb":
		v.feedback(m.F)
	case "candidate":
		v.mu.Lock()
		sess := v.rtc
		v.mu.Unlock()
		if sess != nil && m.Candidate != nil {
			if err := sess.AddCandidate(*m.Candidate); err != nil {
				v.s.d.Log.Debug("webrtc candidate", "err", err)
			}
		}
	case keyPreset:
		name, b, ok := v.s.presetBitrate(m.Preset)
		if !ok {
			v.fail(ctx, "unknown preset")
			return true
		}
		v.mu.Lock()
		v.ceiling, v.preset = b, name
		if v.viewer != nil {
			v.viewer.SetBitrate(b)
			v.est.SetMax(b)
			v.viewer.SetLimit(v.est.Estimate())
		}
		if v.rtc != nil {
			v.rtc.SetBitrate(b)
		}
		v.mu.Unlock()
		return v.send(ctx, map[string]any{"t": keyPreset, keyPreset: name}) == nil
	case keyAudio:
		return v.audio(ctx, m)
	case "keyframe":
		v.mu.Lock()
		if v.viewer != nil {
			v.viewer.RequestKeyframe()
		}
		if v.rtc != nil {
			v.rtc.RequestKeyframe()
		}
		v.mu.Unlock()
	}
	return true
}

// audio turns the WebRTC session's audio track on or off.
func (v *videoConn) audio(ctx context.Context, m videoIn) bool {
	v.mu.Lock()
	sess := v.rtc
	v.mu.Unlock()
	if sess == nil || v.s.d.Audio == nil || !sess.HasAudio() {
		v.fail(ctx, "no WebRTC audio track")
		return true
	}
	if !m.On {
		sess.StopAudio()
		return v.send(ctx, map[string]any{"t": keyAudio, "on": false}) == nil
	}
	bitrate := 0
	if m.Preset == presetLow {
		bitrate = v.s.d.Audio.Options().LowBitrate
	}
	if err := sess.StartAudio(v.s.d.Audio, bitrate); err != nil {
		v.fail(ctx, err.Error())
		return true
	}
	return v.send(ctx, map[string]any{"t": keyAudio, "on": true}) == nil
}

func (v *videoConn) offer(ctx context.Context, m videoIn) bool {
	if v.s.d.RTC == nil {
		v.fail(ctx, "WebRTC is disabled")
		return true
	}
	name, b, ok := v.s.presetBitrate(m.Preset)
	if !ok {
		v.fail(ctx, "unknown preset")
		return true
	}
	v.mu.Lock()
	if v.started() {
		v.mu.Unlock()
		v.fail(ctx, "already streaming")
		return true
	}
	actx, cancel := context.WithTimeout(ctx, 10*time.Second)
	hubs := rtc.Hubs{Main: v.s.d.H264, Baseline: v.s.d.H264Baseline}
	if v.s.d.H264Profile == "baseline" {
		hubs = rtc.Hubs{Baseline: v.s.d.H264}
	}
	sess, answer, err := v.s.d.RTC.Answer(actx, m.SDP, hubs, rtc.Rates{Ceiling: b, Start: v.s.startRate(v.key, b), Preset: name})
	cancel()
	if err != nil {
		v.mu.Unlock()
		v.fail(ctx, "webrtc: "+err.Error())
		return true
	}
	v.rtc, v.ceiling, v.preset = sess, b, name
	v.mu.Unlock()
	go func() {
		select {
		case <-ctx.Done():
		case <-sess.Done():
			if e := sess.Estimate(); e > 0 {
				v.s.rememberRate(v.key, e)
			}
			msg := map[string]string{"t": "closed"}
			if err := sess.Err(); err != nil {
				msg[keyError] = err.Error()
			}
			_ = v.send(ctx, msg)
		}
	}()
	return v.send(ctx, map[string]any{"t": "answer", "sdp": answer, keyPreset: name}) == nil
}

// pump sends access units to a WebCodecs viewer: the header and the data
// as two messages. A write that takes more than 5 seconds ends the
// connection. The link estimate is updated from browser feedback (see
// feedback); without feedback for a second, it is updated every 250 ms
// from the sender's backlog alone.
func (v *videoConn) pump(ctx context.Context, vw *h264enc.Viewer) {
	defer v.cancel()
	defer func() {
		v.mu.Lock()
		e := v.est.Estimate()
		v.mu.Unlock()
		v.s.rememberRate(v.key, e)
	}()
	var cfgID uint32
	var hdr []byte
	var drops uint64
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			v.mu.Lock()
			if d := vw.Drops(); d != drops {
				drops, v.backlog = d, true
			}
			if time.Since(v.lastFB) > time.Second {
				v.updateLocked(bwe.Feedback{Now: time.Now()})
			}
			v.mu.Unlock()
		case au := <-vw.C():
			if au.Config != nil && au.Config.ID != cfgID {
				cfgID = au.Config.ID
				if v.send(ctx, videoConfigMsg{T: "config", Format: "annexb", StreamConfig: au.Config}) != nil {
					return
				}
			}
			now := time.Now()
			hdr = AppendVideoHeader(hdr[:0], au, now)
			v.mu.Lock()
			v.flog.Sent(uint32(au.Seq), now, len(au.Data), au.Key) //nolint:gosec // the frame log keys on the low 32 bits, as the header does
			v.mu.Unlock()
			wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := v.c.Write(wctx, websocket.MessageBinary, hdr)
			if err == nil {
				err = v.c.Write(wctx, websocket.MessageBinary, au.Data)
			}
			cancel()
			if err != nil {
				return
			}
			took := time.Since(now)
			blocked := took > 100*time.Millisecond
			v.mu.Lock()
			if v.sendMs == 0 {
				v.sendMs = float64(took.Microseconds()) / 1000
			} else {
				v.sendMs += 0.1 * (float64(took.Microseconds())/1000 - v.sendMs)
			}
			v.sent.Add(time.Now(), len(hdr)+len(au.Data))
			if blocked || len(vw.C()) >= 3 {
				v.backlog = true
			}
			v.mu.Unlock()
		}
	}
}

// feedback applies a browser report: for each frame its sequence number
// and the receiver-clock microseconds at which the header and the data
// messages arrived.
func (v *videoConn) feedback(f [][3]int64) {
	arr := make([]bwe.Arrival, 0, len(f))
	for _, x := range f {
		arr = append(arr, bwe.Arrival{Seq: uint32(x[0]), Header: x[1], Frame: x[2]}) //nolint:gosec // the browser echoes the header's 32-bit sequence number
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.est == nil {
		return
	}
	now := time.Now()
	q, ok, rate, robust := v.flog.Report(now, arr)
	v.lastFB = now
	if ok {
		v.queue = q
	}
	if robust > 0 {
		v.linkRate = robust
	}
	v.updateLocked(bwe.Feedback{Now: now, QueueDelay: q, HasDelay: ok, Detector: true, Received: rate, LinkRate: robust})
}

// updateLocked completes f with the sent rate and the backlog since the
// last update, runs the estimator and passes the result on. v.mu is held.
func (v *videoConn) updateLocked(f bwe.Feedback) {
	if v.est == nil || v.viewer == nil {
		return
	}
	v.sentRate = v.sent.Rate(f.Now)
	f.Sent = v.sentRate
	f.Backlog = v.backlog
	v.backlog = false
	e := v.est.Update(f)
	v.viewer.SetLimit(e)
	v.viewer.Report(h264enc.LinkStats{
		Transport: "webcodecs", Preset: v.preset, Ceiling: v.ceiling, Estimate: e, Reason: v.est.Reason(),
		QueueMs: float64(v.queue.Microseconds()) / 1000, LinkRate: int(v.linkRate), SentRate: int(v.sentRate),
		Feedback: !v.lastFB.IsZero() && f.Now.Sub(v.lastFB) < time.Second, SendMs: v.sendMs, DriftPPM: v.flog.Drift() * 1e6,
	})
}
