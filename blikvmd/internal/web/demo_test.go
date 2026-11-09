package web

import (
	"bytes"
	"image"
	"image/jpeg"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/audio"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/auth"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264enc"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/hid"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/rtc"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/session"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/stream"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/tlscert"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/ve"
)

// demoCap captures a 320x180 test picture with a moving box and a clock
// bar, 30 times a second. The frame captured in the first 40 ms of each
// wall clock second is white, at the same time as the fake audio's click.
type demoCap struct{ start time.Time }

func (d *demoCap) Read(dst []byte, _ int) ([]byte, time.Time, error) {
	time.Sleep(time.Second / 30)
	now := time.Now()
	img := image.NewYCbCr(image.Rect(0, 0, 320, 180), image.YCbCrSubsampleRatio420)
	for i := range img.Y {
		img.Y[i] = byte(40 + (i%320)/4)
	}
	for i := range img.Cb {
		img.Cb[i], img.Cr[i] = 128, 128
	}
	ms := now.Sub(d.start).Milliseconds()
	bx := int(ms/20) % 280
	for y := 60; y < 100; y++ {
		for x := bx; x < bx+40; x++ {
			img.Y[y*img.YStride+x] = 235
		}
	}
	for x := 0; x < int(ms/10)%320; x++ {
		img.Y[170*img.YStride+x] = 16
	}
	if now.Nanosecond() < int(40*time.Millisecond) {
		for i := range img.Y {
			img.Y[i] = 235
		}
	}
	var b bytes.Buffer
	_ = jpeg.Encode(&b, img, &jpeg.Options{Quality: 80})
	return append(dst, b.Bytes()...), now, nil
}

func (d *demoCap) Close() error { return nil }

// demoBus cycles the USB bus through awake, asleep, waking and a failed
// wakeup, 10 seconds each, so the UI states can be checked.
func demoBus() hid.BusStatus {
	st := hid.BusStatus{State: "configured", RemoteWakeup: true}
	switch time.Now().Unix() / 10 % 4 {
	case 1:
		st.State, st.HostAsleep = "suspended", true
	case 2:
		st.State, st.HostAsleep, st.Wake = "suspended", true, hid.WakeActive
	case 3:
		st.State, st.HostAsleep, st.Wake = "suspended", true, hid.WakeFailed
		st.WakeError = "the host did not resume within 15s; check that it allows this device to wake it"
	}
	return st
}

// demoBusyCap captures a 960x540 picture, half of it fixed noise, which
// makes every JPEG large (like a busy screen for MJPEG), with a box that
// moves (so the software H.264 engine codes only a few macroblocks per
// frame).
type demoBusyCap struct {
	frames [][]byte
	i      int
	// still makes the picture stand still (the same JPEG every time).
	still *atomic.Bool
}

func newDemoBusyCap() *demoBusyCap {
	const w, h = 960, 540
	r := rand.New(rand.NewPCG(1, 2))
	bg := image.NewYCbCr(image.Rect(0, 0, w, h), image.YCbCrSubsampleRatio420)
	for i := range bg.Y {
		bg.Y[i] = byte(40 + (i%w)/8)
		if i < len(bg.Y)/2 {
			bg.Y[i] = byte(r.IntN(256))
		}
	}
	for i := range bg.Cb {
		bg.Cb[i], bg.Cr[i] = 128, 128
		if i < len(bg.Cb)/2 {
			bg.Cb[i], bg.Cr[i] = byte(r.IntN(256)), byte(r.IntN(256))
		}
	}
	d := &demoBusyCap{}
	for n := range 60 {
		img := image.NewYCbCr(bg.Rect, bg.SubsampleRatio)
		copy(img.Y, bg.Y)
		copy(img.Cb, bg.Cb)
		copy(img.Cr, bg.Cr)
		bx := n * 14
		for y := 200; y < 264; y++ {
			for x := bx; x < bx+64; x++ {
				img.Y[y*img.YStride+x] = 235
			}
		}
		var b bytes.Buffer
		_ = jpeg.Encode(&b, img, &jpeg.Options{Quality: 85})
		d.frames = append(d.frames, b.Bytes())
	}
	return d
}

func (d *demoBusyCap) Read(dst []byte, _ int) ([]byte, time.Time, error) {
	time.Sleep(time.Second / 30)
	if d.still == nil || !d.still.Load() {
		d.i = (d.i + 1) % len(d.frames)
	}
	return append(dst, d.frames[d.i]...), time.Now(), nil
}

func (d *demoBusyCap) Close() error { return nil }

// originToHTTPS lets the demo run on plain http://localhost: the server
// accepts only HTTPS origins.
type originToHTTPS struct {
	h     http.Handler
	still *atomic.Bool
}

func (o originToHTTPS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/demo/still" {
		o.still.Store(r.URL.Query().Get("on") == "1")
		return
	}
	if v := r.Header.Get("Origin"); strings.HasPrefix(v, "http://") {
		r.Header.Set("Origin", "https://"+strings.TrimPrefix(v, "http://"))
	}
	o.h.ServeHTTP(w, r)
}

// TestUIDemo serves the UI with a fake capture, the software H.264 engine
// and loopback WebRTC for manual testing in a browser:
//
//	BLIKVMD_UI_DEMO=127.0.0.1:8443 go test -run TestUIDemo -timeout 0 ./internal/web/
//
// then open http://127.0.0.1:8443/ (a loopback origin is a secure context
// for WebCodecs, and the Secure session cookie works there) and log in as
// admin / demo-password. The audio is a quiet tone with a click at every
// whole second, when the picture flashes white; with ?audiotest in the URL
// the page records each click's capture-to-heard latency in
// blikvmdAudio.clicks. BLIKVMD_UI_DEMO_AUDIO_JITTER (for example "1ms")
// adds random error to the fake audio's capture times, as a USB audio
// driver's timestamps have. BLIKVMD_UI_DEMO_PPM makes the fake audio clock run
// that many parts per million fast (or slow, if negative).
// BLIKVMD_UI_DEMO_PICTURE=busy uses a 960x540
// picture whose JPEG frames are large; /demo/still?on=1 and ?on=0 stop
// and start its motion.
func TestUIDemo(t *testing.T) {
	addr := os.Getenv("BLIKVMD_UI_DEMO")
	if addr == "" {
		t.Skip("BLIKVMD_UI_DEMO not set")
	}
	dir := t.TempDir()
	certs, _, err := tlscert.Open("", "", filepath.Join(dir, "tls"), "demo", nil)
	if err != nil {
		t.Fatal(err)
	}
	open := func() (stream.Capturer, error) { return &demoCap{start: time.Now()}, nil }
	w, h := 320, 180
	var still atomic.Bool
	if os.Getenv("BLIKVMD_UI_DEMO_PICTURE") == "busy" {
		busy := newDemoBusyCap()
		t.Logf("busy picture: %d KB per frame", len(busy.frames[0])/1024)
		open = func() (stream.Capturer, error) { return &demoBusyCap{frames: busy.frames, still: &still}, nil }
		w, h = 960, 540
	}
	broker := stream.NewBroker(open, 30, 3*time.Second, quiet())
	hub := h264enc.NewHub(h264enc.BrokerSource(broker), func() (ve.Engine, error) { return ve.NewSoft(), nil },
		h264enc.Options{Entropy: h264.CABAC, MaxBitrate: 50_000_000}, quiet())
	r, err := rtc.New(rtc.Config{Loopback: true, Log: quiet(), MaxBitrate: 50_000_000, Audio: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	s := New(Deps{
		Log: quiet(), Helper: newFakeHelper("demo-password"), TLS: certs, DataDir: dir, Sessions: session.New(time.Hour, time.Hour),
		Limiter: auth.NewLimiter(100, time.Minute, time.Minute), SessionMax: time.Hour,
		Video: broker, VideoInfo: func() VideoInfo { return VideoInfo{Enabled: true, Width: w, Height: h, FPS: 30} },
		Version: "demo", H264: hub, RTC: r, H264Preset: "default", H264Profile: "main", H264StartBitrate: 20_000_000,
		H264Presets: map[string]int{"default": 50_000_000, "low": 8_000_000, "high": 20_000_000}, H264FrameTransfer: 8 * time.Millisecond,
		HID: hid.NewController(&rec{}, &rec{}, nil, 0), USBState: func() string { return "configured" },
		USBBus: demoBus, PasteLayout: "de",
		Audio: audio.NewHub(func() (audio.Source, error) {
			f := audio.NewFakeSource()
			f.PPM, _ = strconv.ParseFloat(os.Getenv("BLIKVMD_UI_DEMO_PPM"), 64)
			f.Jitter, _ = time.ParseDuration(os.Getenv("BLIKVMD_UI_DEMO_AUDIO_JITTER"))
			return f, nil
		}, audio.NewOpus, audio.Options{}, quiet()),
	})
	defer s.Close()
	t.Logf("serving the UI demo on http://%s/ (admin / demo-password)", addr)
	hs := &http.Server{Addr: addr, Handler: originToHTTPS{h: s, still: &still}, ConnContext: ConnContext}
	if err := hs.ListenAndServe(); err != nil {
		t.Fatal(err)
	}
}
