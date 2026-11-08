package web

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/auth"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264enc"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/rtc"
	"github.com/coder/websocket"
	"github.com/pion/webrtc/v4"
)

// H.264 video WebSocket protocol, GET /api/video/ws?csrf=<token>.
//
// Text messages are JSON objects with a type "t". Binary messages from the
// server are frames: a VideoHeaderLen-byte header, then the access unit
// as an Annex B byte stream (IDR frames start with SPS and PPS). Header
// fields, big endian:
//
//	0  uint8  version, VideoFrameVersion
//	1  uint8  flags: VideoFlagKey (IDR), VideoFlagSkip (repeats the picture)
//	2  uint8  QP
//	3  uint8  zero
//	4  uint32 sequence number (low 32 bits)
//	8  int64  capture time, Unix microseconds (server clock)
//	16 int64  send time, Unix microseconds (server clock)
const (
	VideoFrameVersion = 1
	VideoHeaderLen    = 24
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
	b = append(b, VideoFrameVersion, flags, byte(au.QP), 0)
	b = binary.BigEndian.AppendUint32(b, uint32(au.Seq))
	b = binary.BigEndian.AppendUint64(b, uint64(au.Capture.UnixMicro()))
	return binary.BigEndian.AppendUint64(b, uint64(sent.UnixMicro()))
}

type videoIn struct {
	T         string                   `json:"t"`
	Preset    string                   `json:"preset"`
	SDP       string                   `json:"sdp"`
	Candidate *webrtc.ICECandidateInit `json:"candidate"`
	ID        uint32                   `json:"id"`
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
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	viewer  *h264enc.Viewer
	rtc     *rtc.Session
	bitrate int
	preset  string
}

func (v *videoConn) send(msg any) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(v.ctx, 5*time.Second)
	defer cancel()
	return v.c.Write(ctx, websocket.MessageText, b)
}

func (v *videoConn) fail(msg string) { _ = v.send(map[string]string{"t": "error", "error": msg}) }

func (s *Server) presetBitrate(name string) (string, int, bool) {
	if name == "" {
		name = s.d.H264Preset
	}
	b, ok := s.d.H264Presets[name]
	return name, b, ok
}

func (s *Server) handleVideoWS(w http.ResponseWriter, r *http.Request) {
	if s.d.H264 == nil {
		writeErr(w, http.StatusNotFound, "H.264 video is disabled")
		return
	}
	sess := sessionFrom(r)
	if !sameOrigin(r) || !sess.CheckCSRF(r.URL.Query().Get("csrf")) {
		writeErr(w, http.StatusForbidden, "CSRF check failed")
		return
	}
	setSendBuffer(r.Context().Value(connKey{}), StreamSendBuffer)
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(64 << 10)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	v := &videoConn{s: s, c: c, ctx: ctx, cancel: cancel}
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
	if err := v.send(map[string]any{"t": "hello", "presets": presets, "preset": s.d.H264Preset,
		"profile": profile, "webrtc": s.d.RTC != nil, "header_len": VideoHeaderLen}); err != nil {
		return
	}
	go v.housekeeping(r, sess)
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		if !s.sessionStillValid(r, sess) {
			c.Close(websocket.StatusPolicyViolation, "session expired")
			return
		}
		var m videoIn
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		if !v.handle(m) {
			return
		}
	}
}

func (s *Server) sessionStillValid(r *http.Request, sess *auth.Session) bool {
	cur, ok := s.d.Sessions.Get(cookieValue(r))
	return ok && cur == sess && s.credValid(sess)
}

// housekeeping sends statistics every second and ends the connection when
// the login session ends, also for a viewer that never sends anything.
func (v *videoConn) housekeeping(r *http.Request, sess *auth.Session) {
	defer v.cancel()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	n := 0
	for {
		select {
		case <-v.ctx.Done():
			return
		case <-tick.C:
		}
		n++
		if n%5 == 0 && !v.s.sessionStillValid(r, sess) {
			v.c.Close(websocket.StatusPolicyViolation, "session expired")
			return
		}
		if v.send(map[string]any{"t": "stats", "h264": v.s.d.H264.Stats()}) != nil {
			return
		}
	}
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

func (v *videoConn) handle(m videoIn) bool {
	switch m.T {
	case "ping":
		return v.send(map[string]any{"t": "pong", "id": m.ID, "server_us": time.Now().UnixMicro()}) == nil
	case "webcodecs":
		name, b, ok := v.s.presetBitrate(m.Preset)
		if !ok {
			v.fail("unknown preset")
			return true
		}
		v.mu.Lock()
		if v.started() {
			v.mu.Unlock()
			v.fail("already streaming")
			return true
		}
		vw, err := v.s.d.H264.Join(b)
		if err != nil {
			v.mu.Unlock()
			v.fail(err.Error())
			return true
		}
		v.viewer, v.bitrate, v.preset = vw, b, name
		v.mu.Unlock()
		go v.pump(vw)
		return v.send(map[string]any{"t": "started", "transport": "webcodecs", "preset": name}) == nil
	case "offer":
		return v.offer(m)
	case "candidate":
		v.mu.Lock()
		sess := v.rtc
		v.mu.Unlock()
		if sess != nil && m.Candidate != nil {
			if err := sess.AddCandidate(*m.Candidate); err != nil {
				v.s.d.Log.Debug("webrtc candidate", "err", err)
			}
		}
	case "preset":
		name, b, ok := v.s.presetBitrate(m.Preset)
		if !ok {
			v.fail("unknown preset")
			return true
		}
		v.mu.Lock()
		v.bitrate, v.preset = b, name
		if v.viewer != nil {
			v.viewer.SetBitrate(b)
		}
		if v.rtc != nil {
			v.rtc.SetBitrate(b)
		}
		v.mu.Unlock()
		return v.send(map[string]any{"t": "preset", "preset": name}) == nil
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

func (v *videoConn) offer(m videoIn) bool {
	if v.s.d.RTC == nil {
		v.fail("WebRTC is disabled")
		return true
	}
	name, b, ok := v.s.presetBitrate(m.Preset)
	if !ok {
		v.fail("unknown preset")
		return true
	}
	v.mu.Lock()
	if v.started() {
		v.mu.Unlock()
		v.fail("already streaming")
		return true
	}
	ctx, cancel := context.WithTimeout(v.ctx, 10*time.Second)
	sess, answer, err := v.s.d.RTC.Answer(ctx, m.SDP, v.s.d.H264, b)
	cancel()
	if err != nil {
		v.mu.Unlock()
		v.fail("webrtc: " + err.Error())
		return true
	}
	v.rtc, v.bitrate, v.preset = sess, b, name
	v.mu.Unlock()
	go func() {
		select {
		case <-v.ctx.Done():
		case <-sess.Done():
			msg := map[string]string{"t": "closed"}
			if err := sess.Err(); err != nil {
				msg["error"] = err.Error()
			}
			_ = v.send(msg)
		}
	}()
	return v.send(map[string]any{"t": "answer", "sdp": answer, "preset": name}) == nil
}

// pump sends access units to a WebCodecs viewer. A write that takes more
// than 5 seconds ends the connection. While the viewer's queue overflows,
// its bit rate is capped near the rate the socket delivered.
func (v *videoConn) pump(vw *h264enc.Viewer) {
	defer v.cancel()
	var cfgID uint32
	var buf []byte
	est := deliveryEstimate{start: time.Now()}
	for {
		select {
		case <-v.ctx.Done():
			return
		case au := <-vw.C():
			if au.Config != nil && au.Config.ID != cfgID {
				cfgID = au.Config.ID
				if v.send(videoConfigMsg{T: "config", Format: "annexb", StreamConfig: au.Config}) != nil {
					return
				}
			}
			buf = AppendVideoHeader(buf[:0], au, time.Now())
			buf = append(buf, au.Data...)
			ctx, cancel := context.WithTimeout(v.ctx, 5*time.Second)
			err := v.c.Write(ctx, websocket.MessageBinary, buf)
			cancel()
			if err != nil {
				return
			}
			est.add(len(buf))
			v.mu.Lock()
			want := v.bitrate
			v.mu.Unlock()
			if limit, ok := est.update(time.Now(), vw.Drops(), want, v.s.d.H264.Options().MinBitrate); ok {
				vw.SetLimit(limit)
			}
		}
	}
}

// deliveryEstimate caps the bit rate of a WebSocket viewer that falls
// behind: when its queue overflowed in the last second the cap becomes 80%
// of the rate the socket took in that second, and otherwise the cap grows
// by 20% per second until it no longer limits.
type deliveryEstimate struct {
	start time.Time
	bytes int
	drops uint64
	limit int
}

func (d *deliveryEstimate) add(n int) { d.bytes += n }

func (d *deliveryEstimate) update(now time.Time, drops uint64, want, floor int) (int, bool) {
	span := now.Sub(d.start)
	if span < time.Second {
		return 0, false
	}
	rate := int(float64(d.bytes*8) / span.Seconds())
	switch {
	case drops > d.drops:
		d.limit = max(floor, rate*4/5)
		if d.limit >= want {
			d.limit = 0
		}
	case d.limit > 0:
		d.limit = d.limit * 6 / 5
		if d.limit >= want {
			d.limit = 0
		}
	}
	d.drops, d.bytes, d.start = drops, 0, now
	return d.limit, true
}
