package web

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/audio"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/auth"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/clock"
	"github.com/coder/websocket"
)

// Audio WebSocket protocol, GET /api/audio/ws?csrf=<token>.
//
// Text messages are JSON objects with a type "t". Each audio packet from
// the server is one binary message: an AudioHeaderLen-byte header, then
// the payload (one Opus packet, or interleaved signed 16-bit little endian
// PCM). Header fields, big endian; times are Unix microseconds in the
// server clock:
//
//	0  uint8  version, AudioPacketVersion
//	1  uint8  flags: AudioFlagGap (packets were lost before this one)
//	2  uint16 samples per channel
//	4  uint32 sequence number (low 32 bits; lost packets count)
//	8  int64  capture time of the first sample
//	16 int64  send time
//
// From the browser: {"t":"start","format":"opus"|"pcm","preset":"low"} (or
// "bitrate" in bit/s), {"t":"bitrate",...} with the same fields, {"t":"stop"}
// and {"t":"ping","id":N}. From the server: hello, started, stopped, stats
// every second while started, pong, and error.
const (
	AudioPacketVersion = 1
	AudioHeaderLen     = 24
	AudioFlagGap       = 1 << 0
)

// audioMaxAge is how old a packet may be when its turn to be written
// comes; older packets are dropped, so a slow link loses audio instead of
// building up delay.
const audioMaxAge = 200 * time.Millisecond

// audioSendBuffer is the socket send buffer of an audio WebSocket. At
// 140 kbit/s it holds about half a second; a larger buffer would only add
// delay on a slow link.
const audioSendBuffer = 8 << 10

// AppendAudioHeader appends the binary packet header for p.
func AppendAudioHeader(b []byte, p *audio.Packet, gap bool, sent time.Time) []byte {
	var flags byte
	if gap {
		flags |= AudioFlagGap
	}
	b = append(b, AudioPacketVersion, flags)
	b = binary.BigEndian.AppendUint16(b, uint16(p.Samples))               //nolint:gosec // at most 20 ms of samples, far below 65536
	b = binary.BigEndian.AppendUint32(b, uint32(p.Seq))                   //nolint:gosec // the header carries the low 32 bits
	b = binary.BigEndian.AppendUint64(b, uint64(clock.Micros(p.Capture))) //nolint:gosec // an int64 field sent as its bits
	return binary.BigEndian.AppendUint64(b, uint64(clock.Micros(sent)))   //nolint:gosec // an int64 field sent as its bits
}

type audioIn struct {
	T       string `json:"t"`
	Format  string `json:"format"`
	Bitrate int    `json:"bitrate"`
	Preset  string `json:"preset"`
	ID      uint32 `json:"id"`
}

type audioConn struct {
	s      *Server
	c      *websocket.Conn
	o      audio.Options
	wmu    sync.Mutex
	mu     sync.Mutex
	l      *audio.Listener
	stopL  context.CancelFunc
	late   uint64
	sentMs float64
}

func (a *audioConn) write(ctx context.Context, typ websocket.MessageType, b []byte) error {
	a.wmu.Lock()
	defer a.wmu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return a.c.Write(ctx, typ, b)
}

func (a *audioConn) send(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return a.write(ctx, websocket.MessageText, b)
}

func (s *Server) handleAudioWS(w http.ResponseWriter, r *http.Request) {
	if s.d.Audio == nil {
		writeErr(w, http.StatusNotFound, "audio is disabled")
		return
	}
	sess := sessionFrom(r)
	if !sameOrigin(r) || !sess.CheckCSRF(r.URL.Query().Get(keyCSRF)) {
		writeErr(w, http.StatusForbidden, "CSRF check failed")
		return
	}
	setSendBuffer(r.Context().Value(connKey{}), audioSendBuffer)
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = c.CloseNow() }()
	c.SetReadLimit(4096)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	o := s.d.Audio.Options()
	a := &audioConn{s: s, c: c, o: o}
	defer a.stop()
	s.d.Log.Info("audio websocket connected", "ip", clientIP(r), "user", sess.User)
	defer s.d.Log.Info("audio websocket closed", "ip", clientIP(r))
	formats := []string{formatPCM}
	if s.d.Audio.HasOpus() {
		formats = []string{formatOpus, formatPCM}
	}
	if a.send(ctx, map[string]any{"t": "hello", "formats": formats, "rate": o.Rate, "channels": o.Channels,
		"frame_ms": float64(o.Frame.Microseconds()) / 1000, "bitrate": o.Bitrate,
		"presets": map[string]int{"default": o.Bitrate, presetLow: o.LowBitrate}, "header_len": AudioHeaderLen}) != nil {
		return
	}
	go func() {
		defer cancel()
		a.housekeeping(ctx, r, sess)
	}()
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		var m audioIn
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		if !a.handle(ctx, m) {
			return
		}
	}
}

// housekeeping sends statistics every second while started and ends the
// connection when the login session ends.
func (a *audioConn) housekeeping(ctx context.Context, r *http.Request, sess *auth.Session) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if n%5 == 0 && !a.s.sessionStillValid(ctx, r, sess) {
			_ = a.c.Close(websocket.StatusPolicyViolation, "session expired")
			return
		}
		a.mu.Lock()
		on := a.l != nil
		var drops uint64
		if on {
			drops = a.l.Drops()
		}
		late, sendMs := a.late, a.sentMs
		a.mu.Unlock()
		if on && a.send(ctx, map[string]any{"t": "stats", keyAudio: a.s.d.Audio.Stats(), "drops": drops, "late": late, "send_ms": sendMs}) != nil {
			return
		}
	}
}

// handle acts on one message from the browser. It returns false when the
// connection must end.
func (a *audioConn) handle(ctx context.Context, m audioIn) bool {
	o := a.o
	switch m.T {
	case msgPing:
		return a.send(ctx, map[string]any{"t": msgPong, "id": m.ID, keyServerUS: clock.NowMicros()}) == nil
	case "start":
		f := audio.Opus
		if m.Format == formatPCM {
			f = audio.PCM
		} else if m.Format != "" && m.Format != formatOpus {
			_ = a.send(ctx, map[string]string{"t": keyError, keyError: "unknown format " + m.Format})
			return true
		}
		if err := a.start(ctx, f, audioBitrate(o, m)); err != nil {
			_ = a.send(ctx, map[string]string{"t": keyError, keyError: err.Error()})
			return true
		}
		name := formatOpus
		if f == audio.PCM {
			name = formatPCM
		}
		return a.send(ctx, map[string]any{"t": "started", "format": name, "rate": o.Rate, "channels": o.Channels,
			"frame_samples": o.FrameSamples()}) == nil
	case "bitrate":
		a.mu.Lock()
		if a.l != nil {
			a.l.SetBitrate(audioBitrate(o, m))
		}
		a.mu.Unlock()
	case "stop":
		a.stop()
		return a.send(ctx, map[string]string{"t": "stopped"}) == nil
	}
	return true
}

// audioBitrate is the rate a start or bitrate message asks for: the
// "low" preset's rate, or an explicit bit rate, or 0 for the default.
func audioBitrate(o audio.Options, m audioIn) int {
	if m.Preset == presetLow {
		return o.LowBitrate
	}
	return m.Bitrate
}

func (a *audioConn) start(ctx context.Context, f audio.Format, bitrate int) error {
	a.stop()
	l, err := a.s.d.Audio.Join(f, bitrate)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	a.mu.Lock()
	a.l, a.stopL = l, cancel
	a.mu.Unlock()
	go a.pump(ctx, l)
	return nil
}

func (a *audioConn) stop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.l != nil {
		a.l.Close()
		a.stopL()
		a.l, a.stopL = nil, nil
	}
}

// pump writes the listener's packets, dropping those that waited too long.
func (a *audioConn) pump(ctx context.Context, l *audio.Listener) {
	buf := make([]byte, 0, AudioHeaderLen+4096)
	gap := false
	for {
		var p *audio.Packet
		select {
		case <-ctx.Done():
			return
		case p = <-l.C():
		}
		now := time.Now()
		if now.Sub(p.Encoded) > audioMaxAge {
			a.mu.Lock()
			a.late++
			a.mu.Unlock()
			gap = true
			continue
		}
		buf = AppendAudioHeader(buf[:0], p, gap || p.Gap, now)
		buf = append(buf, p.Data...)
		if a.write(ctx, websocket.MessageBinary, buf) != nil {
			return
		}
		gap = false
		a.mu.Lock()
		avgMs(&a.sentMs, time.Since(now))
		a.mu.Unlock()
	}
}

// avgMs moves a moving average in milliseconds a tenth of the way to d.
func avgMs(a *float64, d time.Duration) {
	ms := float64(d.Microseconds()) / 1000
	if *a == 0 {
		*a = ms
	} else {
		*a += 0.1 * (ms - *a)
	}
}
