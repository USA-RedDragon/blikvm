// Package rtc sends the H.264 stream to browsers over WebRTC with pion.
// Signaling is up to the caller (blikvmd uses its authenticated
// WebSocket); only host candidates are gathered, so no STUN or TURN server
// is involved. Picture loss reports (PLI, FIR) ask the encoder for an IDR
// frame. Transport-wide congestion control feedback (when each packet
// arrived) gives the standing queue, the loss and the link rate, which
// drive a bwe.Controller: it raises the bit rate while there is motion and
// the delay stays flat, holds it while the picture rests, and cuts it on
// a standing queue or loss.
package rtc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/bwe"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/clock"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264enc"
	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/logging"
	"github.com/pion/randutil"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
)

// Config sets up the WebRTC server.
type Config struct {
	// UDPPort, if not 0, carries all sessions on one UDP port.
	UDPPort int
	// MinBitrate and MaxBitrate bound the bandwidth estimate.
	MinBitrate, MaxBitrate int
	// FrameTransfer is the latency guard (see bwe.Config.FrameShare).
	FrameTransfer time.Duration
	// Loopback gathers loopback candidates too (for tests).
	Loopback bool
	// Audio offers an Opus track to browsers whose offer has audio.
	Audio bool
	// MaxSessions bounds the open sessions (peer connections), counting
	// those that never connect; 0 means DefaultMaxSessions.
	MaxSessions int
	Log         *slog.Logger
}

// DefaultMaxSessions is the session limit when Config.MaxSessions is 0.
const DefaultMaxSessions = 16

// maxCandidates bounds the remote ICE candidates of one session.
const maxCandidates = 32

// ErrTooManySessions is returned by Answer when MaxSessions sessions are
// open.
var ErrTooManySessions = errors.New("too many WebRTC sessions are open")

// ErrTooManyCandidates is returned by AddCandidate after maxCandidates.
var ErrTooManyCandidates = errors.New("too many ICE candidates")

// Server creates sessions.
type Server struct {
	cfg  Config
	log  *slog.Logger
	conn net.PacketConn
	mux  ice.UDPMux

	mu   sync.Mutex
	live int
}

// New returns a server.
func New(cfg Config) (*Server, error) {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.MinBitrate <= 0 {
		cfg.MinBitrate = 500_000
	}
	if cfg.MaxBitrate < cfg.MinBitrate {
		cfg.MaxBitrate = max(cfg.MinBitrate, 20_000_000)
	}
	if cfg.MaxSessions <= 0 {
		cfg.MaxSessions = DefaultMaxSessions
	}
	s := &Server{cfg: cfg, log: cfg.Log}
	if cfg.UDPPort > 0 {
		conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: cfg.UDPPort})
		if err != nil {
			return nil, fmt.Errorf("webrtc udp port: %w", err)
		}
		s.conn = conn
		s.mux = webrtc.NewICEUDPMux(nil, conn)
	}
	return s, nil
}

// Close releases the shared UDP port.
func (s *Server) Close() error {
	if s.mux != nil {
		s.mux.Close()
	}
	if s.conn != nil {
		return s.conn.Close()
	}
	return nil
}

func fmtp(profileLevelID string) string {
	return "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=" + profileLevelID
}

// skipInterface leaves out container and virtual bridges.
func skipInterface(name string) bool {
	for _, p := range []string{"docker", "veth", "br-", "virbr", "cni", "flannel", "cali", "tailscale", "wg"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

type slogWriter struct{ l *slog.Logger }

func (w slogWriter) Write(p []byte) (int, error) {
	w.l.Debug("pion", "msg", strings.TrimSpace(string(p)))
	return len(p), nil
}

func (s *Server) api(obs *twccObserver, profileLevelID string) (*webrtc.API, error) {
	me := &webrtc.MediaEngine{}
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: fmtp(profileLevelID),
			RTCPFeedback: []webrtc.RTCPFeedback{{Type: "ccm", Parameter: "fir"}, {Type: webrtc.TypeRTCPFBTransportCC}},
		},
		PayloadType: 102,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}
	if s.cfg.Audio {
		if err := me.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: opusFmtp},
			PayloadType:        111,
		}, webrtc.RTPCodecTypeAudio); err != nil {
			return nil, err
		}
	}
	reg := &interceptor.Registry{}
	reg.Add(twccFactory{obs})
	if err := webrtc.ConfigureTWCCHeaderExtensionSender(me, reg); err != nil {
		return nil, err
	}
	if err := webrtc.ConfigureNack(me, reg); err != nil {
		return nil, err
	}
	if err := webrtc.ConfigureRTCPReports(reg); err != nil {
		return nil, err
	}
	se := webrtc.SettingEngine{}
	lf := logging.NewDefaultLoggerFactory()
	lf.Writer = slogWriter{s.log}
	se.LoggerFactory = lf
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6})
	se.SetIncludeLoopbackCandidate(s.cfg.Loopback)
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	se.SetInterfaceFilter(func(name string) bool { return !skipInterface(name) })
	if s.mux != nil {
		se.SetICEUDPMux(s.mux)
	}
	return webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithInterceptorRegistry(reg), webrtc.WithSettingEngine(se)), nil
}

// Session is one peer connection.
type Session struct {
	s       *Server
	pc      *webrtc.PeerConnection
	track   *webrtc.TrackLocalStaticRTP
	hub     *h264enc.Hub
	done    chan struct{}
	once    sync.Once
	start   sync.Once
	mu      sync.Mutex
	closed  bool
	viewer  *h264enc.Viewer
	rates   Rates
	ctl     *bwe.Controller
	err     error
	sent    bwe.SentMeter
	keyAt   time.Time
	keySize int
	delays  bwe.DelayTracker
	queue   time.Duration
	rate    float64
	sendMs  float64
	lastFB  time.Time
	audio   audioState
	cands   int
}

// Rates are a session's bit rate settings in bit/s.
type Rates struct {
	// Ceiling is the preset's rate; the estimate never exceeds it.
	Ceiling int
	// Start is the first estimate.
	Start  int
	Preset string
}

// Answer creates a session for a browser offer that receives video, and
// returns it with the answer SDP, which already holds all candidates. The
// session uses the hub of the best profile the browser offers (see
// negotiate). The encoder starts when the connection is up.
func (s *Server) Answer(ctx context.Context, offer string, hubs Hubs, r Rates) (*Session, string, error) {
	pick, err := negotiate(offer, hubs)
	if err != nil {
		return nil, "", err
	}
	hub := pick.hub
	if r.Ceiling <= 0 {
		r.Ceiling = hub.Options().DefaultBitrate
	}
	if r.Start <= 0 || r.Start > r.Ceiling {
		r.Start = r.Ceiling
	}
	s.mu.Lock()
	if s.live >= s.cfg.MaxSessions {
		s.mu.Unlock()
		return nil, "", ErrTooManySessions
	}
	s.live++
	s.mu.Unlock()
	obs := &twccObserver{}
	api, err := s.api(obs, pick.profileLevelID)
	if err != nil {
		s.release()
		return nil, "", err
	}
	pc, err := api.NewPeerConnection(webrtc.Configuration{BundlePolicy: webrtc.BundlePolicyMaxBundle})
	if err != nil {
		s.release()
		return nil, "", err
	}
	sess := &Session{s: s, pc: pc, hub: hub, done: make(chan struct{}), rates: r,
		ctl: bwe.New(bwe.MeasuredConfig(r.Start, s.cfg.MinBitrate, r.Ceiling, bwe.FrameShare(s.cfg.FrameTransfer, hub.Options().FPS)))}
	obs.mu.Lock()
	obs.report = sess.feedback
	obs.mu.Unlock()
	fail := func(err error) (*Session, string, error) {
		sess.Close()
		return nil, "", err
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return fail(fmt.Errorf("offer: %w", err))
	}
	sess.track, err = webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: fmtp(pick.profileLevelID)}, "video", "blikvmd")
	if err != nil {
		return fail(err)
	}
	sender, err := pc.AddTrack(sess.track)
	if err != nil {
		return fail(err)
	}
	video := 0
	for _, tr := range pc.GetTransceivers() {
		if tr.Kind() == webrtc.RTPCodecTypeVideo {
			video++
		}
	}
	if video != 1 {
		return fail(errors.New("offer must have exactly one video section"))
	}
	if err := sess.addAudio(offer); err != nil {
		return fail(err)
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return fail(fmt.Errorf("answer: %w", err))
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		return fail(err)
	}
	select {
	case <-gathered:
	case <-ctx.Done():
		return fail(ctx.Err())
	case <-time.After(5 * time.Second):
		return fail(errors.New("ICE gathering timed out"))
	}
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		s.log.Debug("webrtc state", "state", st.String())
		switch st {
		case webrtc.PeerConnectionStateConnected:
			sess.startOnce()
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			sess.Close()
		case webrtc.PeerConnectionStateUnknown, webrtc.PeerConnectionStateNew,
			webrtc.PeerConnectionStateConnecting, webrtc.PeerConnectionStateDisconnected:
		}
	})
	go sess.readRTCP(sender)
	return sess, pc.LocalDescription().SDP, nil
}

func (s *Server) release() {
	s.mu.Lock()
	s.live--
	s.mu.Unlock()
}

// AddCandidate adds a remote ICE candidate from the browser, up to
// maxCandidates.
func (c *Session) AddCandidate(cand webrtc.ICECandidateInit) error {
	c.mu.Lock()
	c.cands++
	n := c.cands
	c.mu.Unlock()
	if n > maxCandidates {
		return ErrTooManyCandidates
	}
	return c.pc.AddICECandidate(cand)
}

// Done is closed when the session ends.
func (c *Session) Done() <-chan struct{} { return c.done }

// Err returns why the session ended, if it failed.
func (c *Session) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// SetBitrate changes the ceiling.
func (c *Session) SetBitrate(bps int) {
	c.mu.Lock()
	c.rates.Ceiling = bps
	c.ctl.SetMax(bps)
	v := c.viewer
	e := c.ctl.Estimate()
	c.mu.Unlock()
	if v != nil {
		v.SetBitrate(bps)
		v.SetLimit(e)
	}
}

// Hub returns the encoder the session uses.
func (c *Session) Hub() *h264enc.Hub { return c.hub }

// Estimate returns the current link estimate in bit/s.
func (c *Session) Estimate() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ctl.Estimate()
}

// Link returns the last link report of the session.
func (c *Session) Link() (h264enc.LinkStats, bool) {
	c.mu.Lock()
	v := c.viewer
	c.mu.Unlock()
	if v == nil {
		return h264enc.LinkStats{}, false
	}
	return v.Link()
}

// RequestKeyframe asks for an IDR frame.
func (c *Session) RequestKeyframe() {
	c.mu.Lock()
	v := c.viewer
	c.mu.Unlock()
	if v != nil {
		v.RequestKeyframe()
	}
}

// Close ends the session.
func (c *Session) Close() {
	c.once.Do(func() {
		close(c.done)
		c.mu.Lock()
		c.closed = true
		v := c.viewer
		c.mu.Unlock()
		if v != nil {
			v.Close()
		}
		c.stopAudio()
		_ = c.pc.Close()
		c.s.release()
	})
}

func (c *Session) startOnce() { c.start.Do(c.join) }

func (c *Session) join() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	v, err := c.hub.Join(c.rates.Ceiling)
	if err != nil {
		c.err = err
		c.mu.Unlock()
		c.s.log.Warn("webrtc viewer refused", "err", err)
		c.Close()
		return
	}
	c.viewer = v
	v.SetLimit(c.ctl.Estimate())
	c.mu.Unlock()
	go c.send(v)
	go c.control()
}

// RTPTimestamp returns the RTP timestamp of a frame captured at t: the
// capture time on the process time base (see package clock) at 90 kHz,
// modulo 2^32. A browser can take the capture time back from it
// (requestVideoFrameCallback gives the rtpTimestamp) for the
// capture-to-display latency.
func RTPTimestamp(t time.Time) uint32 { return uint32(clock.Micros(t) * 9 / 100) } //nolint:gosec // modulo 2^32 on purpose

// rtpMTU is the largest RTP payload; it leaves room for the header,
// extensions and SRTP on a 1500 byte path.
const rtpMTU = 1200

func (c *Session) send(v *h264enc.Viewer) {
	var pay codecs.H264Payloader
	seq := uint16(randutil.NewMathRandomGenerator().Intn(1 << 16)) //nolint:gosec // Intn(1<<16) is in [0,65535]
	for {
		select {
		case <-c.done:
			return
		case au := <-v.C():
			c.mu.Lock()
			c.sent.Add(time.Now(), len(au.Data))
			if au.Key {
				c.keyAt, c.keySize = time.Now(), len(au.Data)
			}
			c.mu.Unlock()
			start := time.Now()
			ts := RTPTimestamp(au.Capture)
			payloads := pay.Payload(rtpMTU, au.Data)
			for i, p := range payloads {
				pkt := &rtp.Packet{Header: rtp.Header{Version: 2, Marker: i == len(payloads)-1, SequenceNumber: seq, Timestamp: ts}, Payload: p}
				seq++
				if err := c.track.WriteRTP(pkt); err != nil {
					c.s.log.Debug("webrtc write", "err", err)
					break
				}
			}
			c.mu.Lock()
			avgMs(&c.sendMs, time.Since(start))
			c.mu.Unlock()
		}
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

// keyDrain is added to the time a key frame takes at the measured link
// rate; feedback for packets sent until then does not count as queue,
// since the frames after a key frame wait behind it.
const keyDrain = 100 * time.Millisecond

// feedback applies one transport-wide congestion control report.
func (c *Session) feedback(r twccReport) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.viewer == nil {
		return
	}
	if r.robust > 0 {
		c.rate = r.robust
	}
	drain := 200 * time.Millisecond
	if c.rate > 0 {
		drain = time.Duration(float64(c.keySize*8)/c.rate*float64(time.Second)) + keyDrain
	}
	f := bwe.Feedback{Now: r.now, Detector: true, Received: r.linkRate, LinkRate: r.robust,
		Loss: float64(r.lost) / float64(r.lost+r.received)}
	if r.now.Sub(c.keyAt) > drain {
		c.queue = c.delays.Add(r.now, r.minDelay)
		f.QueueDelay, f.HasDelay = c.queue, true
	}
	c.lastFB = r.now
	c.updateLocked(f)
}

// updateLocked completes f with the sent rate and passes the new
// estimate on. c.mu is held.
func (c *Session) updateLocked(f bwe.Feedback) {
	f.Sent = c.sent.Rate(f.Now)
	e := c.ctl.Update(f)
	c.viewer.SetLimit(max(e-c.audioRate(f.Now), c.s.cfg.MinBitrate))
	c.viewer.Report(h264enc.LinkStats{Transport: "webrtc", Preset: c.rates.Preset, Ceiling: c.rates.Ceiling, Estimate: e,
		Reason: c.ctl.Reason(), SentRate: int(f.Sent), LinkRate: int(c.rate),
		QueueMs: float64(c.queue.Microseconds()) / 1000, Feedback: f.Now.Sub(c.lastFB) < time.Second, SendMs: c.sendMs, DriftPPM: c.delays.Drift() * 1e6})
}

// control updates the estimate every 250 ms while no feedback arrives, so
// a browser without transport-wide feedback stays at the start rate.
func (c *Session) control() {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case now := <-t.C:
			c.mu.Lock()
			if now.Sub(c.lastFB) > time.Second {
				c.updateLocked(bwe.Feedback{Now: now})
			}
			c.mu.Unlock()
		}
	}
}

func (c *Session) readRTCP(sender *webrtc.RTPSender) {
	for {
		pkts, _, err := sender.ReadRTCP()
		if err != nil {
			return
		}
		for _, p := range pkts {
			switch p.(type) {
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				c.RequestKeyframe()
			}
		}
	}
}
