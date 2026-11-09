package rtc

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264/h264test"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264enc"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/stream"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/ve"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
)

// quiet() returns a logger that discards everything.
func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

type sub struct {
	ch   chan *stream.Frame
	once sync.Once
	gone chan struct{}
}

func (s *sub) C() <-chan *stream.Frame { return s.ch }
func (s *sub) Close()                  { s.once.Do(func() { close(s.gone) }) }

type source struct {
	subs chan *sub
}

func (s *source) open() h264enc.FrameSub {
	x := &sub{ch: make(chan *stream.Frame), gone: make(chan struct{})}
	s.subs <- x
	return x
}

type client struct {
	pc    *webrtc.PeerConnection
	mu    sync.Mutex
	aus   [][]byte
	ssrc  webrtc.SSRC
	got   chan struct{}
	track chan struct{}
}

func newClient(t *testing.T, profile string) *client {
	me := &webrtc.MediaEngine{}
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
			SDPFmtpLine:  "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=" + profile,
			RTCPFeedback: []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}, {Type: webrtc.TypeRTCPFBTransportCC}}},
		PayloadType: 96,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		t.Fatal(err)
	}
	reg := &interceptor.Registry{}
	if err := webrtc.ConfigureTWCCSender(me, reg); err != nil {
		t.Fatal(err)
	}
	if err := webrtc.ConfigureRTCPReports(reg); err != nil {
		t.Fatal(err)
	}
	se := webrtc.SettingEngine{}
	se.SetIncludeLoopbackCandidate(true)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithInterceptorRegistry(reg), webrtc.WithSettingEngine(se)).
		NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	c := &client{pc: pc, got: make(chan struct{}, 1000), track: make(chan struct{})}
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		t.Fatal(err)
	}
	pc.OnTrack(func(tr *webrtc.TrackRemote, rcv *webrtc.RTPReceiver) {
		go drainRTCP(rcv)
		c.mu.Lock()
		c.ssrc = tr.SSRC()
		c.mu.Unlock()
		close(c.track)
		var dep codecs.H264Packet
		var cur []byte
		for {
			p, _, err := tr.ReadRTP()
			if err != nil {
				return
			}
			nal, err := dep.Unmarshal(p.Payload)
			if err != nil {
				continue
			}
			cur = append(cur, nal...)
			if p.Marker {
				c.mu.Lock()
				c.aus = append(c.aus, cur)
				c.mu.Unlock()
				cur = nil
				c.got <- struct{}{}
			}
		}
	})
	return c
}

func (c *client) offer(t *testing.T) string {
	o, err := c.pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	done := webrtc.GatheringCompletePromise(c.pc)
	if err := c.pc.SetLocalDescription(o); err != nil {
		t.Fatal(err)
	}
	<-done
	return c.pc.LocalDescription().SDP
}

func (c *client) wait(t *testing.T, n int) [][]byte {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		c.mu.Lock()
		if len(c.aus) >= n {
			out := append([][]byte(nil), c.aus...)
			c.mu.Unlock()
			return out
		}
		c.mu.Unlock()
		select {
		case <-c.got:
		case <-deadline:
			t.Fatalf("received %d of %d access units", len(c.aus), n)
		}
	}
}

func isIDR(au []byte) bool {
	for _, n := range h264.SplitAnnexB(au) {
		if len(n) > 0 && n[0]&31 == h264.NALIDR {
			return true
		}
	}
	return false
}

func expected(t *testing.T, img []byte) h264test.Frame {
	m, err := jpeg.Decode(bytes.NewReader(img))
	if err != nil {
		t.Fatal(err)
	}
	pic := h264.NewPicture(64, 48)
	yc, ok := m.(*image.YCbCr)
	if !ok {
		t.Fatalf("decoded %T, want *image.YCbCr", m)
	}
	ve.ToPicture(yc, pic)
	return h264test.Frame{Y: pic.Y, Cb: pic.Cb, Cr: pic.Cr}
}

func run(t *testing.T, udpPort int) {
	src := &source{subs: make(chan *sub, 4)}
	hub := h264enc.NewHub(src.open, func() (ve.Engine, error) { return ve.NewSoft(), nil },
		h264enc.Options{Entropy: h264.CABAC, MinIDRGap: time.Millisecond, Queue: 64}, quiet())
	srv, err := New(Config{UDPPort: udpPort, Loopback: true, Log: quiet()})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	c := newClient(t, "4d001f")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, answer, err := srv.Answer(ctx, c.offer(t), Hubs{Main: hub}, Rates{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := c.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		t.Fatal(err)
	}
	var s *sub
	select {
	case s = <-src.subs:
	case <-time.After(10 * time.Second):
		t.Fatal("encoder did not start on connect")
	}
	t0 := time.Now()
	var imgs [][]byte
	send := func(i int) {
		img := h264test.JPEG(t, 64, 48, i%6)
		imgs = append(imgs, img)
		s.ch <- &stream.Frame{Data: img, Time: t0.Add(time.Duration(i) * time.Second / 30)}
	}
	for i := 0; i < 6; i++ {
		send(i)
		c.wait(t, i+1)
	}
	<-c.track
	c.mu.Lock()
	ssrc := c.ssrc
	c.mu.Unlock()
	if err := c.pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: uint32(ssrc)}}); err != nil {
		t.Fatal(err)
	}
	// No frame follows the PLI, so the hub answers it from the current
	// picture; the next frame is a P frame again.
	aus := c.wait(t, 7)
	if !isIDR(aus[0]) || isIDR(aus[1]) {
		t.Fatal("stream does not start with exactly one IDR frame")
	}
	if !isIDR(aus[6]) {
		t.Fatal("PLI did not give an IDR frame")
	}
	send(6)
	aus = c.wait(t, 8)
	if isIDR(aus[7]) {
		t.Fatal("the frame after the IDR frame is an IDR frame too")
	}
	imgs = append(imgs[:6:6], imgs[5], imgs[6])
	var all []byte
	for _, au := range aus {
		all = append(all, au...)
	}
	got := h264test.Decode(t, all, 64, 48)
	if len(got) != 8 {
		t.Fatalf("decoded %d pictures", len(got))
	}
	for i := range got {
		w := expected(t, imgs[i])
		if !bytes.Equal(got[i].Y, w.Y) || !bytes.Equal(got[i].Cb, w.Cb) || !bytes.Equal(got[i].Cr, w.Cr) {
			t.Fatalf("picture %d differs from its source", i)
		}
	}
	sess.Close()
	select {
	case <-s.gone:
	case <-time.After(10 * time.Second):
		t.Fatal("encoder still subscribed after the session closed")
	}
}

func TestWebRTCStream(t *testing.T) { run(t, 0) }

func TestWebRTCSinglePort(t *testing.T) {
	l, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	addr, ok := l.LocalAddr().(*net.UDPAddr)
	if !ok {
		t.Fatalf("local address %T", l.LocalAddr())
	}
	port := addr.Port
	l.Close()
	run(t, port)
}

func TestRejectsOfferWithoutProfile(t *testing.T) {
	hub := h264enc.NewHub(func() h264enc.FrameSub { return nil }, nil, h264enc.Options{}, quiet())
	srv, err := New(Config{Loopback: true, Log: quiet()})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	c := newClient(t, "42e01f")
	if _, _, err := srv.Answer(context.Background(), c.offer(t), Hubs{Main: hub}, Rates{}); err == nil {
		t.Fatal("answered an offer without Main profile")
	}
	if _, _, err := srv.Answer(context.Background(), "v=0 nonsense", Hubs{Main: hub}, Rates{}); err == nil {
		t.Fatal("answered garbage")
	}
}

// Offer fixtures in testdata/offers: chrome-155-linux and
// firefox-157-no-openh264 were captured from those browsers on Linux
// (createOffer with one receive-only video transceiver). firefox-openh264
// is the Firefox offer with the H.264 lines Firefox adds when its OpenH264
// plugin is installed (written by hand: the plugin is downloaded on first
// use and was not available here). safari-like is written by hand with
// the H.264 formats Safari offers (High and Constrained Baseline, modes 1
// and 0).
func offerFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "offers", name+".sdp"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestNegotiate(t *testing.T) {
	main := h264enc.NewHub(nil, nil, h264enc.Options{Entropy: h264.CABAC}, quiet())
	base := h264enc.NewHub(nil, nil, h264enc.Options{Entropy: h264.CAVLC}, quiet())
	both := Hubs{Main: main, Baseline: base}
	baseOnly := Hubs{Baseline: base}
	cases := []struct {
		offer string
		hubs  Hubs
		hub   *h264enc.Hub
		pli   string
		err   error
	}{
		{"chrome-155-linux", both, main, "4d001f", nil},
		{"chrome-155-linux", baseOnly, base, "42e01f", nil},
		{"firefox-openh264", both, base, "42e01f", nil},
		{"firefox-openh264", baseOnly, base, "42e01f", nil},
		{"firefox-openh264", Hubs{Main: main}, nil, "", ErrNoProfile},
		{"firefox-157-no-openh264", both, nil, "", ErrNoH264},
		{"safari-like", both, main, "640c1f", nil},
		{"safari-like", baseOnly, base, "42e01f", nil},
	}
	for _, c := range cases {
		got, err := negotiate(offerFixture(t, c.offer), c.hubs)
		if !errors.Is(err, c.err) || got.hub != c.hub || got.profileLevelID != c.pli {
			t.Errorf("%s: hub main=%v pli %q err %v", c.offer, got.hub == main, got.profileLevelID, err)
		}
	}
	mode0 := "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 97\r\na=rtpmap:97 H264/90000\r\na=fmtp:97 profile-level-id=42e01f\r\n"
	if _, err := negotiate(mode0, both); !errors.Is(err, ErrMode0) {
		t.Errorf("mode 0 only: %v", err)
	}
	noFmtp := "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 97\r\na=rtpmap:97 H264/90000\r\n"
	if _, err := negotiate(noFmtp, both); !errors.Is(err, ErrMode0) {
		t.Errorf("no fmtp (Baseline, mode 0): %v", err)
	}
}

// TestAnswerFirefox answers the Firefox offer with OpenH264: the answer
// takes its packetization mode 1 format (payload type 126, 42e01f).
func TestAnswerFirefox(t *testing.T) {
	main := h264enc.NewHub(nil, nil, h264enc.Options{Entropy: h264.CABAC}, quiet())
	base := h264enc.NewHub(nil, nil, h264enc.Options{Entropy: h264.CAVLC}, quiet())
	srv, err := New(Config{Loopback: true, Log: quiet()})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	sess, answer, err := srv.Answer(context.Background(), offerFixture(t, "firefox-openh264"), Hubs{Main: main, Baseline: base}, Rates{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if sess.Hub() != base {
		t.Fatal("Firefox did not get the Constrained Baseline encoder")
	}
	if !strings.Contains(answer, "a=rtpmap:126 H264/90000") || !strings.Contains(answer, "profile-level-id=42e01f") ||
		!strings.Contains(answer, "packetization-mode=1") || strings.Contains(answer, "a=rtpmap:97 ") {
		t.Fatalf("answer:\n%s", answer)
	}
}

// drainRTCP reads the receiver's RTCP, as a browser does; pion runs the
// receive-side report interceptor (which answers sender reports) only
// for RTCP that is read.
func drainRTCP(r *webrtc.RTPReceiver) {
	for {
		if _, _, err := r.ReadRTCP(); err != nil {
			return
		}
	}
}

func TestRTPTimestamp(t *testing.T) {
	a := time.UnixMicro(1_700_000_000_000_000)
	if d := RTPTimestamp(a.Add(time.Second)) - RTPTimestamp(a); d != 90000 {
		t.Fatalf("one second is %d ticks", d)
	}
	if d := RTPTimestamp(a.Add(time.Second/30)) - RTPTimestamp(a); d < 2999 || d > 3000 {
		t.Fatalf("one frame is %d ticks", d)
	}
}

// TestWebRTCBaselineViewer: a browser that offers only Constrained
// Baseline (like Firefox with OpenH264) gets the Constrained Baseline
// encoder; the Main encoder does not start, and the pictures decode
// exactly.
func TestWebRTCBaselineViewer(t *testing.T) {
	mainSrc := &source{subs: make(chan *sub, 4)}
	baseSrc := &source{subs: make(chan *sub, 4)}
	opt := h264enc.Options{Entropy: h264.CABAC, MinIDRGap: time.Millisecond, Queue: 64}
	mainHub := h264enc.NewHub(mainSrc.open, func() (ve.Engine, error) { return ve.NewSoft(), nil }, opt, quiet())
	opt.Entropy = h264.CAVLC
	baseHub := h264enc.NewHub(baseSrc.open, func() (ve.Engine, error) { return ve.NewSoft(), nil }, opt, quiet())
	srv, err := New(Config{Loopback: true, Log: quiet()})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	c := newClient(t, "42e01f")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, answer, err := srv.Answer(ctx, c.offer(t), Hubs{Main: mainHub, Baseline: baseHub}, Rates{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := c.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		t.Fatal(err)
	}
	var s *sub
	select {
	case s = <-baseSrc.subs:
	case <-mainSrc.subs:
		t.Fatal("the Main encoder started for a Baseline viewer")
	case <-time.After(10 * time.Second):
		t.Fatal("encoder did not start on connect")
	}
	t0 := time.Now()
	var imgs [][]byte
	for i := 0; i < 5; i++ {
		img := h264test.JPEG(t, 64, 48, i)
		imgs = append(imgs, img)
		s.ch <- &stream.Frame{Data: img, Time: t0.Add(time.Duration(i) * time.Second / 30)}
		c.wait(t, i+1)
	}
	aus := c.wait(t, 5)
	sps := h264.SplitAnnexB(aus[0])[0]
	if sps[0]&31 != h264.NALSPS || sps[1] != h264.ProfileBaseline || sps[2] != 0xe0 {
		t.Fatalf("SPS % x is not Constrained Baseline", sps[:4])
	}
	var all []byte
	for _, au := range aus {
		all = append(all, au...)
	}
	got := h264test.Decode(t, all, 64, 48)
	if len(got) != 5 {
		t.Fatalf("decoded %d pictures", len(got))
	}
	for i := range got {
		w := expected(t, imgs[i])
		if !bytes.Equal(got[i].Y, w.Y) || !bytes.Equal(got[i].Cb, w.Cb) || !bytes.Equal(got[i].Cr, w.Cr) {
			t.Fatalf("picture %d differs from its source", i)
		}
	}
	if mainHub.Viewers() != 0 || baseHub.Viewers() != 1 {
		t.Fatalf("viewers: main %d, baseline %d", mainHub.Viewers(), baseHub.Viewers())
	}
}
