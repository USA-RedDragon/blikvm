// Package rtc sends the H.264 stream to browsers over WebRTC with pion.
// Signaling is up to the caller (blikvmd uses its authenticated
// WebSocket); only host candidates are gathered, so no STUN or TURN server
// is involved. Picture loss reports (PLI, FIR) ask the encoder for an IDR
// frame. The send-side delay detector (GCC over transport-wide congestion
// control feedback) drives a bwe.Controller, which raises the bit rate
// while there is motion and the delay stays flat, holds it while the
// picture rests, and cuts it on rising delay or loss.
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
	"github.com/pion/interceptor/pkg/cc"
	"github.com/pion/interceptor/pkg/gcc"
	"github.com/pion/logging"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

// Config sets up the WebRTC server.
type Config struct {
	// UDPPort, if not 0, carries all sessions on one UDP port.
	UDPPort int
	// ProfileLevelID is the SDP profile-level-id of the stream.
	ProfileLevelID string
	// MinBitrate and MaxBitrate bound the bandwidth estimate.
	MinBitrate, MaxBitrate int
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

func (s *Server) api(bitrate int) (*webrtc.API, <-chan cc.BandwidthEstimator, error) {
	me := &webrtc.MediaEngine{}
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: s.fmtp(),
			RTCPFeedback: []webrtc.RTCPFeedback{{Type: "ccm", Parameter: "fir"}, {Type: webrtc.TypeRTCPFBTransportCC}},
		},
		PayloadType: 102,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, nil, err
	}
	reg := &interceptor.Registry{}
	ests := make(chan cc.BandwidthEstimator, 1)
	ccf, err := cc.NewInterceptor(func() (cc.BandwidthEstimator, error) {
		return gcc.NewSendSideBWE(gcc.SendSideBWEInitialBitrate(bitrate), gcc.SendSideBWEMinBitrate(s.cfg.MinBitrate),
			gcc.SendSideBWEMaxBitrate(s.cfg.MaxBitrate), gcc.SendSideBWEPacer(gcc.NewNoOpPacer()))
	})
	if err != nil {
		return nil, nil, err
	}
	ccf.OnNewPeerConnection(func(_ string, e cc.BandwidthEstimator) {
		select {
		case ests <- e:
		default:
		}
	})
	reg.Add(ccf)
	if err := webrtc.ConfigureTWCCHeaderExtensionSender(me, reg); err != nil {
		return nil, nil, err
	}
	if err := webrtc.ConfigureNack(me, reg); err != nil {
		return nil, nil, err
	}
	if err := webrtc.ConfigureRTCPReports(reg); err != nil {
		return nil, nil, err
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
	return webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithInterceptorRegistry(reg), webrtc.WithSettingEngine(se)), ests, nil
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
	track   *webrtc.TrackLocalStaticSample
	hub     *h264enc.Hub
	done    chan struct{}
	once    sync.Once
	start   sync.Once
	mu      sync.Mutex
	closed  bool
	viewer  *h264enc.Viewer
	rates   Rates
	ctl     *bwe.Controller
	est     cc.BandwidthEstimator
	err     error
	sent    atomic.Int64
	lastKey atomic.Int64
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
	api, ests, err := s.api(max(s.cfg.MinBitrate, min(s.cfg.MaxBitrate, r.Start)))
	if err != nil {
		return nil, "", err
	}
	pc, err := api.NewPeerConnection(webrtc.Configuration{BundlePolicy: webrtc.BundlePolicyMaxBundle})
	if err != nil {
		return nil, "", err
	}
	sess := &Session{s: s, pc: pc, hub: hub, done: make(chan struct{}), rates: r,
		ctl: bwe.New(bwe.WebRTCConfig(r.Start, s.cfg.MinBitrate, r.Ceiling))}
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
	sess.track, err = webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: s.fmtp()}, "video", "blikvmd")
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
	select {
	case sess.est = <-ests:
	default:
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

func (c *Session) send(v *h264enc.Viewer) {
	var last time.Time
	for {
		select {
		case <-c.done:
			return
		case au := <-v.C():
			d := time.Second / 30
			if !last.IsZero() {
				d = max(time.Millisecond, min(time.Second, au.Capture.Sub(last)))
			}
			last = au.Capture
			c.sent.Add(int64(len(au.Data)))
			if au.Key {
				c.lastKey.Store(time.Now().UnixNano())
			}
			if err := c.track.WriteSample(media.Sample{Data: au.Data, Duration: d, Timestamp: au.Capture}); err != nil {
				c.s.log.Debug("webrtc write", "err", err)
			}
		}
	}
}

const (
	controlInterval = 200 * time.Millisecond
	lossThreshold   = 0.1
	// keyHold is how long GCC overuse is ignored after a key frame, which
	// is several frames long and briefly queues on a link that runs near
	// the bit rate.
	keyHold = 400 * time.Millisecond
)

// control feeds the GCC detector into the estimator every 200 ms. The GCC
// estimate itself is used only as the rate to fall back to on overuse,
// because it follows the received rate and collapses on a resting screen.
func (c *Session) control(v *h264enc.Viewer) {
	t := time.NewTicker(controlInterval)
	defer t.Stop()
	last := time.Now()
	for {
		select {
		case <-c.done:
			return
		case now := <-t.C:
			f := bwe.Feedback{Now: now, Detector: c.est != nil}
			if dt := now.Sub(last).Seconds(); dt > 0 {
				f.Sent = float64(c.sent.Swap(0)*8) / dt
			}
			last = now
			if c.est != nil {
				st := c.est.GetStats()
				usage, _ := st["usage"].(string)
				f.Loss, _ = st["averageLoss"].(float64)
				recentKey := now.Sub(time.Unix(0, c.lastKey.Load())) < keyHold
				f.Overuse = usage == "overuse" && !recentKey
				f.Underuse = usage == "underuse"
				if f.Overuse || f.Loss > lossThreshold {
					f.Received = float64(c.est.GetTargetBitrate())
				}
			}
			c.mu.Lock()
			e := c.ctl.Update(f)
			stats := h264enc.LinkStats{Transport: "webrtc", Preset: c.rates.Preset, Ceiling: c.rates.Ceiling, Estimate: e,
				Reason: c.ctl.Reason(), SentRate: int(f.Sent), Feedback: c.est != nil}
			if c.est != nil {
				stats.LinkRate = c.est.GetTargetBitrate()
			}
			c.mu.Unlock()
			v.SetLimit(e)
			v.Report(stats)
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
