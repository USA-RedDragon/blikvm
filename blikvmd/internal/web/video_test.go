package web

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264/h264test"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264enc"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/rtc"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/stream"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/ve"
	"github.com/coder/websocket"
	"github.com/pion/interceptor"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
)

type chanSub struct {
	ch   chan *stream.Frame
	gone chan struct{}
}

func (s *chanSub) C() <-chan *stream.Frame { return s.ch }
func (s *chanSub) Close()                  { close(s.gone) }

type videoEnv struct {
	*env
	subs chan *chanSub
	hub  *h264enc.Hub
	t0   time.Time
	n    int
	imgs [][]byte
}

func newVideoEnv(t *testing.T) *videoEnv {
	e := newEnv(t, true)
	v := &videoEnv{env: e, subs: make(chan *chanSub, 8), t0: time.Now()}
	v.hub = h264enc.NewHub(func() h264enc.FrameSub {
		s := &chanSub{ch: make(chan *stream.Frame), gone: make(chan struct{})}
		v.subs <- s
		return s
	}, func() (ve.Engine, error) { return ve.NewSoft(), nil },
		h264enc.Options{Entropy: h264.CABAC, MinIDRGap: time.Millisecond, Queue: 64, IdleStop: 50 * time.Millisecond}, quiet)
	r, err := rtc.New(rtc.Config{ProfileLevelID: "4d001f", Loopback: true, Log: quiet})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	d := e.s.d
	d.H264, d.RTC, d.H264Preset, d.H264Profile = v.hub, r, "default", "main"
	d.H264Presets = map[string]int{"default": 8_000_000, "high": 20_000_000}
	d.SetupChanged = nil
	s := New(d)
	t.Cleanup(s.Close)
	e.s = s
	e.srv.Close()
	e.srv = httptest.NewTLSServer(s)
	t.Cleanup(e.srv.Close)
	jar, _ := cookiejar.New(nil)
	e.c = e.srv.Client()
	e.c.Jar = jar
	return v
}

func (v *videoEnv) dial(t *testing.T, csrf string) (*websocket.Conn, context.Context) {
	t.Helper()
	u, _ := url.Parse(v.srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	c, _, err := websocket.Dial(ctx, "wss://"+u.Host+"/api/video/ws?csrf="+url.QueryEscape(csrf), &websocket.DialOptions{HTTPClient: v.c})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.CloseNow() })
	c.SetReadLimit(16 << 20)
	return c, ctx
}

func (v *videoEnv) sub(t *testing.T) *chanSub {
	t.Helper()
	select {
	case s := <-v.subs:
		return s
	case <-time.After(10 * time.Second):
		t.Fatal("encoder did not subscribe")
		return nil
	}
}

func (v *videoEnv) send(s *chanSub, variant int) {
	img := h264test.JPEG(nil, 64, 48, variant)
	v.imgs = append(v.imgs, img)
	s.ch <- &stream.Frame{Data: img, Time: v.t0.Add(time.Duration(v.n) * time.Second / 30)}
	v.n++
}

func sendJSON(t *testing.T, ctx context.Context, c *websocket.Conn, m any) {
	t.Helper()
	b, _ := json.Marshal(m)
	if err := c.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
}

// next returns the next message other than stats.
func next(t *testing.T, ctx context.Context, c *websocket.Conn) (map[string]any, []byte) {
	t.Helper()
	for {
		typ, data, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if typ == websocket.MessageBinary {
			return nil, data
		}
		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatal(err)
		}
		if m["t"] != "stats" {
			return m, nil
		}
	}
}

func TestVideoWSAuth(t *testing.T) {
	v := newVideoEnv(t)
	u, _ := url.Parse(v.srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	opts := &websocket.DialOptions{HTTPClient: v.c}
	if _, resp, err := websocket.Dial(ctx, "wss://"+u.Host+"/api/video/ws?csrf=x", opts); err == nil || resp.StatusCode != 401 {
		t.Fatalf("no login accepted: %v", err)
	}
	csrf := v.login(t)
	if _, resp, err := websocket.Dial(ctx, "wss://"+u.Host+"/api/video/ws?csrf=bad", opts); err == nil || resp.StatusCode != 403 {
		t.Fatalf("bad csrf accepted: %v", err)
	}
	opts.HTTPHeader = http.Header{"Origin": {"https://evil.example"}}
	if _, _, err := websocket.Dial(ctx, "wss://"+u.Host+"/api/video/ws?csrf="+url.QueryEscape(csrf), opts); err == nil {
		t.Fatal("foreign origin accepted")
	}
	c, ctx2 := v.dial(t, csrf)
	m, _ := next(t, ctx2, c)
	if m["t"] != "hello" || m["preset"] != "default" || m["webrtc"] != true || m["header_len"] != float64(VideoHeaderLen) {
		t.Fatalf("hello %v", m)
	}
	v.do(t, "POST", "/api/logout", csrf, nil, nil)
	sendJSON(t, ctx2, c, map[string]any{"t": "ping", "id": 1})
	if _, _, err := c.Read(ctx2); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		for {
			if _, _, err = c.Read(ctx2); err != nil {
				break
			}
		}
		if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Fatalf("socket not closed after logout: %v", err)
		}
	}
}

func picture(t *testing.T, img []byte) h264test.Frame {
	m, err := jpeg.Decode(bytes.NewReader(img))
	if err != nil {
		t.Fatal(err)
	}
	pic := h264.NewPicture(64, 48)
	ve.ToPicture(m.(*image.YCbCr), pic)
	return h264test.Frame{Y: pic.Y, Cb: pic.Cb, Cr: pic.Cr}
}

func TestVideoWSWebCodecs(t *testing.T) {
	v := newVideoEnv(t)
	c, ctx := v.dial(t, v.login(t))
	next(t, ctx, c)
	sendJSON(t, ctx, c, map[string]any{"t": "webcodecs", "preset": "nope"})
	if m, _ := next(t, ctx, c); m["t"] != "error" {
		t.Fatalf("unknown preset: %v", m)
	}
	sendJSON(t, ctx, c, map[string]any{"t": "webcodecs", "preset": "high"})
	if m, _ := next(t, ctx, c); m["t"] != "started" || m["preset"] != "high" {
		t.Fatalf("start: %v", m)
	}
	s := v.sub(t)
	if got := v.hub.Stats().Viewers; got != 1 {
		t.Fatalf("%d viewers", got)
	}
	v.send(s, 0)
	cfg, _ := next(t, ctx, c)
	if cfg["t"] != "config" || cfg["format"] != "annexb" || cfg["codec"] != "avc1.4D0029" || cfg["width"] != float64(64) {
		t.Fatalf("config %v", cfg)
	}
	avcc, _ := base64.StdEncoding.DecodeString(cfg["avcc"].(string))
	if len(avcc) < 8 || avcc[1] != 77 {
		t.Fatalf("avcC % x", avcc)
	}
	var stream []byte
	var seq uint32
	for i := 0; i < 8; i++ {
		if i == 5 {
			sendJSON(t, ctx, c, map[string]any{"t": "keyframe"})
			time.Sleep(100 * time.Millisecond)
		}
		if i > 0 {
			v.send(s, i%6)
		}
		_, f := next(t, ctx, c)
		if len(f) < VideoHeaderLen || f[0] != VideoFrameVersion {
			t.Fatalf("frame header % x", f[:min(len(f), 24)])
		}
		key := f[1]&VideoFlagKey != 0
		if key != (i == 0 || i == 5) {
			t.Fatalf("frame %d key %v", i, key)
		}
		n := binary.BigEndian.Uint32(f[4:])
		if n != seq+1 {
			t.Fatalf("seq %d after %d", n, seq)
		}
		seq = n
		capUs := int64(binary.BigEndian.Uint64(f[8:]))
		if want := v.t0.Add(time.Duration(i) * time.Second / 30).UnixMicro(); capUs != want {
			t.Fatalf("capture time %d, want %d", capUs, want)
		}
		if sent := int64(binary.BigEndian.Uint64(f[16:])); sent < capUs {
			t.Fatal("send time before capture time")
		}
		stream = append(stream, f[VideoHeaderLen:]...)
	}
	got := h264test.Decode(t, stream, 64, 48)
	if len(got) != 8 {
		t.Fatalf("%d pictures", len(got))
	}
	for i := range got {
		w := picture(t, v.imgs[i])
		if !bytes.Equal(got[i].Y, w.Y) || !bytes.Equal(got[i].Cb, w.Cb) || !bytes.Equal(got[i].Cr, w.Cr) {
			t.Fatalf("picture %d differs", i)
		}
	}
	_, st := v.do(t, "GET", "/api/status", "", nil, nil)
	h := st["video"].(map[string]any)["h264"].(map[string]any)
	if h["viewers"] != float64(1) || h["engine"] != "soft" {
		t.Fatalf("status h264 %v", h)
	}
	c.Close(websocket.StatusNormalClosure, "")
	select {
	case <-s.gone:
	case <-time.After(5 * time.Second):
		t.Fatal("encoder still running after the viewer left")
	}
}

func TestVideoWSWebRTC(t *testing.T) {
	v := newVideoEnv(t)
	c, ctx := v.dial(t, v.login(t))
	next(t, ctx, c)
	me := &webrtc.MediaEngine{}
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
			SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=4d001f"},
		PayloadType: 96,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		t.Fatal(err)
	}
	se := webrtc.SettingEngine{}
	se.SetIncludeLoopbackCandidate(true)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithInterceptorRegistry(&interceptor.Registry{}), webrtc.WithSettingEngine(se)).
		NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	idr := make(chan struct{}, 1)
	pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		var dep codecs.H264Packet
		for {
			p, _, err := tr.ReadRTP()
			if err != nil {
				return
			}
			nal, err := dep.Unmarshal(p.Payload)
			if err != nil {
				continue
			}
			for _, n := range h264.SplitAnnexB(nal) {
				if len(n) > 0 && n[0]&31 == h264.NALIDR {
					select {
					case idr <- struct{}{}:
					default:
					}
				}
			}
		}
	})
	offer, _ := pc.CreateOffer(nil)
	pc.SetLocalDescription(offer)
	pc.OnICECandidate(func(cand *webrtc.ICECandidate) {
		if cand != nil {
			init := cand.ToJSON()
			b, _ := json.Marshal(map[string]any{"t": "candidate", "candidate": init})
			c.Write(ctx, websocket.MessageText, b)
		}
	})
	sendJSON(t, ctx, c, map[string]any{"t": "offer", "sdp": pc.LocalDescription().SDP})
	m, _ := next(t, ctx, c)
	if m["t"] != "answer" {
		t.Fatalf("answer: %v", m)
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: m["sdp"].(string)}); err != nil {
		t.Fatal(err)
	}
	s := v.sub(t)
	go func() {
		for i := 0; i < 10; i++ {
			select {
			case s.ch <- &stream.Frame{Data: h264test.JPEG(nil, 64, 48, i%6), Time: time.Now()}:
			case <-s.gone:
				return
			}
		}
	}()
	select {
	case <-idr:
	case <-time.After(10 * time.Second):
		t.Fatal("no IDR frame over WebRTC")
	}
	sendJSON(t, ctx, c, map[string]any{"t": "offer", "sdp": "x"})
	if m, _ := next(t, ctx, c); m["t"] != "error" {
		t.Fatalf("second offer: %v", m)
	}
}

func TestDeliveryEstimate(t *testing.T) {
	t0 := time.Unix(0, 0)
	d := deliveryEstimate{start: t0}
	d.add(250_000)
	if l, ok := d.update(t0.Add(time.Second), 1, 8_000_000, 500_000); !ok || l != 1_600_000 {
		t.Fatalf("after a drop: %d %v", l, ok)
	}
	if _, ok := d.update(t0.Add(1500*time.Millisecond), 1, 8_000_000, 500_000); ok {
		t.Fatal("updated before a second passed")
	}
	l, _ := d.update(t0.Add(2*time.Second), 1, 8_000_000, 500_000)
	if l != 1_920_000 {
		t.Fatalf("recovery: %d", l)
	}
	for i := 3; i < 20; i++ {
		l, _ = d.update(t0.Add(time.Duration(i)*time.Second), 1, 8_000_000, 500_000)
	}
	if l != 0 {
		t.Fatalf("cap kept: %d", l)
	}
}
