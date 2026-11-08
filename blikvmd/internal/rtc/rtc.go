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
	"sync/atomic"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/bwe"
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
	// ProfileLevelID is the SDP profile-level-id of the stream.
	ProfileLevelID string
	// MinBitrate and MaxBitrate bound the bandwidth estimate.
	MinBitrate, MaxBitrate int
	// FrameTransfer is the latency guard (see bwe.Config.FrameShare).
	FrameTransfer time.Duration
	// Loopback gathers loopback candidates too (for tests).
	Loopback bool
	Log      *slog.Logger
}

// Server creates sessions.
type Server struct {
	cfg  Config
	log  *slog.Logger
	conn net.PacketConn
	mux  ice.UDPMux
}

// New returns a server.
func New(cfg Config) (*Server, error) {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.ProfileLevelID == "" {
		cfg.ProfileLevelID = "4d001f"
	}
	if cfg.MinBitrate <= 0 {
		cfg.MinBitrate = 500_000
	}
	if cfg.MaxBitrate < cfg.MinBitrate {
		cfg.MaxBitrate = max(cfg.MinBitrate, 20_000_000)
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

func (s *Server) fmtp() string {
	return "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=" + s.cfg.ProfileLevelID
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

func (s *Server) api(obs *twccObserver) (*webrtc.API, error) {
	me := &webrtc.MediaEngine{}
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: s.fmtp(),
			RTCPFeedback: []webrtc.RTCPFeedback{{Type: "ccm", Parameter: "fir"}, {Type: webrtc.TypeRTCPFBTransportCC}},
		},
		PayloadType: 102,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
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

// offersProfile reports whether the offer has an H.264 format with the
// profile_idc and constraint flags of profileLevelID (the level may differ,
// as RFC 6184 allows) and packetization mode 1. pion also accepts a codec
// that matches by name only, which would send Main to a Baseline decoder.
func offersProfile(offer, profileLevelID string) bool {
	want := "profile-level-id=" + strings.ToLower(profileLevelID[:4])
	for _, l := range strings.Split(offer, "\n") {
		l = strings.ToLower(strings.TrimSpace(l))
		if !strings.HasPrefix(l, "a=fmtp:") {
			continue
		}
		pm, pl := false, false
		for _, kv := range strings.Split(l[strings.IndexByte(l, ' ')+1:], ";") {
			kv = strings.TrimSpace(kv)
			pm = pm || kv == "packetization-mode=1"
			pl = pl || (strings.HasPrefix(kv, want) && len(kv) == len(want)+2)
		}
		if pm && pl {
			return true
		}
	}
	return false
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
	sent    atomic.Int64
	keyAt   time.Time
	keySize int
	delays  bwe.DelayTracker
	queue   time.Duration
	rate    float64
	sendMs  float64
	lastFB  time.Time
	lastUp  time.Time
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
// encoder starts when the connection is up.
func (s *Server) Answer(ctx context.Context, offer string, hub *h264enc.Hub, r Rates) (*Session, string, error) {
	if r.Ceiling <= 0 {
		r.Ceiling = hub.Options().DefaultBitrate
	}
	if r.Start <= 0 || r.Start > r.Ceiling {
		r.Start = r.Ceiling
	}
	obs := &twccObserver{}
	api, err := s.api(obs)
	if err != nil {
		return nil, "", err
	}
	pc, err := api.NewPeerConnection(webrtc.Configuration{BundlePolicy: webrtc.BundlePolicyMaxBundle})
	if err != nil {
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
	if !offersProfile(offer, s.cfg.ProfileLevelID) {
		return fail(fmt.Errorf("the browser does not offer H.264 profile %s with packetization-mode=1", s.cfg.ProfileLevelID[:4]))
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return fail(fmt.Errorf("offer: %w", err))
	}
	sess.track, err = webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: s.fmtp()}, "video", "blikvmd")
	if err != nil {
		return fail(err)
	}
	sender, err := pc.AddTrack(sess.track)
	if err != nil {
		return fail(err)
	}
	if len(pc.GetTransceivers()) != 1 {
		return fail(errors.New("offer must have exactly one video section"))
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
		}
	})
	go sess.readRTCP(sender)
	return sess, pc.LocalDescription().SDP, nil
}

// AddCandidate adds a remote ICE candidate from the browser.
func (c *Session) AddCandidate(cand webrtc.ICECandidateInit) error {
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

// Estimate returns the current link estimate in bit/s.
func (c *Session) Estimate() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ctl.Estimate()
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
		_ = c.pc.Close()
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
	go c.control(v)
}

// RTPTimestamp returns the RTP timestamp of a frame captured at t: the
// capture time in the server clock at 90 kHz, modulo 2^32. A browser can
// take the capture time back from it (requestVideoFrameCallback gives the
// rtpTimestamp) for the capture-to-display latency.
func RTPTimestamp(t time.Time) uint32 { return uint32(t.UnixMicro() * 9 / 100) }

// rtpMTU is the largest RTP payload; it leaves room for the header,
// extensions and SRTP on a 1500 byte path.
const rtpMTU = 1200

func (c *Session) send(v *h264enc.Viewer) {
	var pay codecs.H264Payloader
	seq := uint16(randutil.NewMathRandomGenerator().Intn(1 << 16))
	for {
		select {
		case <-c.done:
			return
		case au := <-v.C():
			c.sent.Add(int64(len(au.Data)))
			if au.Key {
				c.mu.Lock()
				c.keyAt, c.keySize = time.Now(), len(au.Data)
				c.mu.Unlock()
			}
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

// updateLocked completes f with the sent rate since the last update and
// passes the new estimate on. c.mu is held.
func (c *Session) updateLocked(f bwe.Feedback) {
	if dt := f.Now.Sub(c.lastUp).Seconds(); !c.lastUp.IsZero() && dt > 0 {
		f.Sent = float64(c.sent.Swap(0)*8) / dt
	} else {
		c.sent.Store(0)
	}
	c.lastUp = f.Now
	e := c.ctl.Update(f)
	c.viewer.SetLimit(e)
	c.viewer.Report(h264enc.LinkStats{Transport: "webrtc", Preset: c.rates.Preset, Ceiling: c.rates.Ceiling, Estimate: e,
		Reason: c.ctl.Reason(), SentRate: int(f.Sent), LinkRate: int(c.rate),
		QueueMs: float64(c.queue.Microseconds()) / 1000, Feedback: f.Now.Sub(c.lastFB) < time.Second, SendMs: c.sendMs})
}

// control updates the estimate every 250 ms while no feedback arrives, so
// a browser without transport-wide feedback stays at the start rate.
func (c *Session) control(v *h264enc.Viewer) {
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
