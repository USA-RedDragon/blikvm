package screen

import (
	"image"
	"image/color"
	"io"
	"log/slog"
	"testing"
	"time"
)

func sample() Status {
	return Status{Title: "BliKVM v4", Hostname: "blikvm", IP: "192.0.2.10", TempC: 48.5, HasTemp: true,
		Uptime: "1d 2h 3m", Load1: 0.25, MemUsedPct: 31, Viewers: 2, USB: "configured", ATX: true, PowerLED: true}
}

func TestRenderDeterministic(t *testing.T) {
	a := Render(sample(), 240, 240)
	b := Render(sample(), 240, 240)
	if a.Bounds().Dx() != 240 || a.Bounds().Dy() != 240 {
		t.Fatal("size")
	}
	if string(a.Pix) != string(b.Pix) {
		t.Fatal("render not deterministic")
	}
	if got := a.RGBAAt(2, 2); got != colHeader {
		t.Fatalf("header pixel %v", got)
	}
	if got := a.RGBAAt(2, 238); got != colBG {
		t.Fatalf("background pixel %v", got)
	}
	lit := 0
	for y := 40; y < 240; y++ {
		for x := 0; x < 240; x++ {
			if a.RGBAAt(x, y) != colBG {
				lit++
			}
		}
	}
	if lit < 1000 {
		t.Fatalf("only %d text pixels", lit)
	}
	s := sample()
	s.PowerLED = false
	c := Render(s, 240, 240)
	if string(c.Pix) == string(a.Pix) {
		t.Fatal("power LED change not drawn")
	}
	found := false
	for y := 40; y < 240 && !found; y++ {
		for x := 0; x < 240; x++ {
			if a.RGBAAt(x, y) == colOn {
				found = true
				break
			}
		}
	}
	if !found {
		t.Fatal("power on dot missing")
	}
}

func TestRenderLongValues(t *testing.T) {
	s := sample()
	s.Hostname = "a-very-long-hostname-that-does-not-fit-on-the-panel.example.com"
	img := Render(s, 240, 240)
	if img == nil {
		t.Fatal()
	}
	if fit(rowFace, s.Hostname, 100) == s.Hostname {
		t.Fatal("long value not shortened")
	}
}

func TestRGB565Rotation(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 3, 2))
	img.SetRGBA(0, 0, color.RGBA{0xff, 0, 0, 0xff})
	img.SetRGBA(2, 1, color.RGBA{0, 0, 0xff, 0xff})
	px := func(buf []byte, stride, x, y int) uint16 {
		o := y*stride + x*2
		return uint16(buf[o]) | uint16(buf[o+1])<<8
	}
	const red, blue = 0xf800, 0x001f
	cases := []struct {
		rot            int
		w              int
		rx, ry, bx, by int
	}{
		{0, 3, 0, 0, 2, 1},
		{90, 2, 1, 0, 0, 2},
		{180, 3, 2, 1, 0, 0},
		{270, 2, 0, 2, 1, 0},
	}
	for _, c := range cases {
		buf := ToRGB565(img, c.rot, 0)
		stride := c.w * 2
		if px(buf, stride, c.rx, c.ry) != red || px(buf, stride, c.bx, c.by) != blue {
			t.Errorf("rotation %d: wrong pixel placement", c.rot)
		}
	}
	buf := ToRGB565(img, 0, 16)
	if len(buf) != 32 || px(buf, 16, 2, 1) != blue {
		t.Fatal("stride not honored")
	}
}

func TestHasKey(t *testing.T) {
	bm := "800000000000 0 0 0 0 0 0"
	if !HasKey(bm, 431) {
		t.Fatal("bit 431 not found")
	}
	if HasKey(bm, 116) || HasKey("", 431) {
		t.Fatal("false positive")
	}
}

type fakePanel struct {
	frames [][]byte
	bl     []bool
}

func (f *fakePanel) Size() (int, int, int) { return 240, 240, 480 }
func (f *fakePanel) Write(b []byte) error {
	f.frames = append(f.frames, append([]byte(nil), b...))
	return nil
}
func (f *fakePanel) SetBacklight(on bool) error {
	f.bl = append(f.bl, on)
	return nil
}

func newTestScreen(p *fakePanel, st *Status, setup *SetupView, mode string, reboot func() error) *Screen {
	src := Source{
		Status:  func() Status { return *st },
		Address: func() (string, string) { return "192.0.2.7", "https://192.0.2.7/" },
		Setup: func() (SetupView, bool) {
			if setup == nil || setup.Code == "" {
				return SetupView{}, false
			}
			return *setup, true
		},
	}
	return New(p, src, Options{Rotation: 270, Interval: 3 * time.Second, RebootMode: mode, Reboot: reboot},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestScreenSkipsUnchanged(t *testing.T) {
	p := &fakePanel{}
	st := sample()
	s := newTestScreen(p, &st, nil, "", nil)
	now := time.Unix(1000, 0)
	for i := 0; i < 3; i++ {
		if d := s.Update(now); d != 3*time.Second {
			t.Fatalf("status page interval %v", d)
		}
	}
	if len(p.frames) != 1 || len(p.frames[0]) != 240*480 {
		t.Fatalf("%d frames written", len(p.frames))
	}
	st.Viewers = 3
	s.Update(now)
	if len(p.frames) != 2 {
		t.Fatal("change not written")
	}
}

func lastFrameIs(t *testing.T, p *fakePanel, img *image.RGBA) {
	t.Helper()
	if len(p.frames) == 0 || string(p.frames[len(p.frames)-1]) != string(ToRGB565(img, 270, 480)) {
		t.Fatal("unexpected view on the panel")
	}
}

func TestScreenSetupView(t *testing.T) {
	p := &fakePanel{}
	st := sample()
	setup := &SetupView{URL: "https://192.0.2.7/", Code: "K7RWD", Left: time.Minute, Life: 3 * time.Minute}
	s := newTestScreen(p, &st, setup, "", nil)
	now := time.Unix(1000, 0)
	if d := s.Update(now); d != time.Second {
		t.Fatalf("setup view interval %v", d)
	}
	lastFrameIs(t, p, RenderSetup(*setup, 240, 240))

	s.Event(KeyDisplayToggle, true, now)
	s.Update(now)
	if p.bl[len(p.bl)-1] {
		t.Fatal("toggle did not turn the screen off")
	}
	now = now.Add(29 * time.Second)
	s.Update(now)
	if p.bl[len(p.bl)-1] {
		t.Fatal("setup view came back early")
	}
	now = now.Add(time.Second)
	s.Update(now)
	if !p.bl[len(p.bl)-1] {
		t.Fatal("setup view did not come back after 30 s")
	}

	s.Event(KeyDisplayToggle, true, now)
	s.Update(now)
	setup.Code = "WXYZ3"
	s.Update(now.Add(time.Second))
	if !p.bl[len(p.bl)-1] {
		t.Fatal("new code did not turn the screen on")
	}
	lastFrameIs(t, p, RenderSetup(*setup, 240, 240))

	setup.Code = ""
	s.Update(now.Add(2 * time.Second))
	lastFrameIs(t, p, Render(st, 240, 240))
}

func TestScreenInfoLightsBacklight(t *testing.T) {
	p := &fakePanel{}
	st := sample()
	s := newTestScreen(p, &st, nil, RebootDryRun, nil)
	now := time.Unix(1000, 0)
	s.Update(now)
	s.Event(KeyDisplayToggle, true, now)
	s.Update(now)
	s.Event(KeyInfo, true, now)
	s.Event(KeyInfo, false, now.Add(100*time.Millisecond))
	s.Update(now.Add(200 * time.Millisecond))
	if !p.bl[len(p.bl)-1] {
		t.Fatal("info view did not turn the backlight on")
	}
	lastFrameIs(t, p, RenderInfo("192.0.2.7", "https://192.0.2.7/", 240, 240))
	s.Update(now.Add(11 * time.Second))
	if p.bl[len(p.bl)-1] {
		t.Fatal("screen not back off after the info view")
	}
}

func TestScreenRebootModes(t *testing.T) {
	for _, mode := range []string{RebootEnabled, RebootDryRun, RebootDisabled} {
		p := &fakePanel{}
		st := sample()
		calls := make(chan struct{}, 2)
		s := newTestScreen(p, &st, nil, mode, func() error { calls <- struct{}{}; return nil })
		now := time.Unix(1000, 0)
		s.Update(now)
		s.Event(KeyInfo, true, now)
		now = now.Add(2500 * time.Millisecond)
		s.Update(now)
		if mode == RebootDisabled {
			if s.buttons.Phase() != Idle {
				t.Fatal("disabled mode started the hold")
			}
			continue
		}
		lastFrameIs(t, p, RenderHold(0.4, 240, 240))
		now = now.Add(3 * time.Second)
		s.Update(now)
		s.Event(KeyInfo, false, now)
		now = now.Add(2 * time.Second)
		if d := s.Update(now); d != 100*time.Millisecond {
			t.Fatalf("countdown interval %v", d)
		}
		lastFrameIs(t, p, RenderCountdown(3, 240, 240))
		now = now.Add(3 * time.Second)
		s.Update(now)
		lastFrameIs(t, p, RenderRebooting(mode != RebootEnabled, 240, 240))
		select {
		case <-calls:
			if mode != RebootEnabled {
				t.Fatalf("%s: reboot called", mode)
			}
		case <-time.After(200 * time.Millisecond):
			if mode == RebootEnabled {
				t.Fatal("reboot not called")
			}
		}
		if mode == RebootDryRun {
			s.Update(now.Add(4 * time.Second))
			lastFrameIs(t, p, Render(st, 240, 240))
		}
	}
}

func TestRenderSetupShowsCode(t *testing.T) {
	v := SetupView{URL: "https://192.0.2.7/", Code: "K7RWD", Left: 90 * time.Second, Life: 3 * time.Minute}
	a := RenderSetup(v, 240, 240)
	v.Code = "K7RWE"
	if string(RenderSetup(v, 240, 240).Pix) == string(a.Pix) {
		t.Fatal("code not drawn")
	}
	v.Code = "K7RWD"
	v.Left = 60 * time.Second
	b := RenderSetup(v, 240, 240)
	if string(b.Pix) == string(a.Pix) {
		t.Fatal("timer bar not drawn")
	}
	count := func(img *image.RGBA) int {
		n := 0
		for x := 0; x < 240; x++ {
			if img.RGBAAt(x, 195) == colAccent {
				n++
			}
		}
		return n
	}
	if ca, cb := count(a), count(b); ca != 90 || cb != 60 {
		t.Fatalf("bar widths %d and %d, want 90 and 60", ca, cb)
	}
	if a.RGBAAt(2, 2) != colHeader {
		t.Fatal("no header")
	}
}

func TestRenderOtherViews(t *testing.T) {
	for name, img := range map[string]*image.RGBA{
		"info":      RenderInfo("192.0.2.7", "https://192.0.2.7/", 240, 240),
		"hold":      RenderHold(0.4, 240, 240),
		"countdown": RenderCountdown(3, 240, 240),
		"rebooting": RenderRebooting(true, 240, 240),
	} {
		if img.Bounds().Dx() != 240 || img.Bounds().Dy() != 240 {
			t.Errorf("%s: size %v", name, img.Bounds())
		}
	}
	if string(RenderHold(0.4, 240, 240).Pix) == string(RenderHold(0.6, 240, 240).Pix) {
		t.Fatal("hold progress not drawn")
	}
	if string(RenderCountdown(3, 240, 240).Pix) == string(RenderCountdown(2, 240, 240).Pix) {
		t.Fatal("countdown number not drawn")
	}
	white := 0
	img := RenderInfo("192.0.2.7", "https://192.0.2.7/", 240, 240)
	for y := 0; y < 180; y++ {
		for x := 0; x < 240; x++ {
			if img.RGBAAt(x, y) == colWhite {
				white++
			}
		}
	}
	if white < 5000 {
		t.Fatalf("QR code missing (%d white pixels)", white)
	}
}

func TestScreenInfoClosesOnPress(t *testing.T) {
	p := &fakePanel{}
	st := sample()
	s := newTestScreen(p, &st, nil, RebootDryRun, nil)
	now := time.Unix(1000, 0)
	s.Update(now)
	s.Event(KeyInfo, true, now)
	s.Event(KeyInfo, false, now.Add(100*time.Millisecond))
	s.Update(now.Add(200 * time.Millisecond))
	lastFrameIs(t, p, RenderInfo("192.0.2.7", "https://192.0.2.7/", 240, 240))

	s.Event(KeyInfo, true, now.Add(2*time.Second))
	s.Update(now.Add(2100 * time.Millisecond))
	lastFrameIs(t, p, RenderInfo("192.0.2.7", "https://192.0.2.7/", 240, 240))
	s.Event(KeyInfo, false, now.Add(2200*time.Millisecond))
	s.Update(now.Add(2300 * time.Millisecond))
	lastFrameIs(t, p, Render(st, 240, 240))
	if !p.bl[len(p.bl)-1] {
		t.Fatal("screen turned off when the info view closed")
	}
}

func TestScreenToggleClosesInfo(t *testing.T) {
	for _, startOn := range []bool{true, false} {
		p := &fakePanel{}
		st := sample()
		s := newTestScreen(p, &st, nil, RebootDryRun, nil)
		now := time.Unix(1000, 0)
		s.Update(now)
		if !startOn {
			s.Event(KeyDisplayToggle, true, now)
			s.Update(now)
		}
		s.Event(KeyInfo, true, now)
		s.Event(KeyInfo, false, now.Add(100*time.Millisecond))
		s.Update(now.Add(200 * time.Millisecond))
		if !p.bl[len(p.bl)-1] {
			t.Fatal("info view not lit")
		}
		s.Event(KeyDisplayToggle, true, now.Add(time.Second))
		s.Update(now.Add(1100 * time.Millisecond))
		if p.bl[len(p.bl)-1] {
			t.Fatalf("start on %v: toggle during the info view left the screen lit", startOn)
		}
		s.Event(KeyDisplayToggle, true, now.Add(2*time.Second))
		s.Update(now.Add(2100 * time.Millisecond))
		if !p.bl[len(p.bl)-1] {
			t.Fatalf("start on %v: second toggle did not turn the screen on", startOn)
		}
		lastFrameIs(t, p, Render(st, 240, 240))
	}
}

func lit(p *fakePanel) bool { return len(p.bl) > 0 && p.bl[len(p.bl)-1] }

func TestTimeoutAndStartOff(t *testing.T) {
	p := &fakePanel{}
	s := New(p, Source{Status: func() Status { return Status{} }}, Options{Interval: time.Second, Timeout: time.Minute}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	now := time.Now()
	s.Update(now)
	if !lit(p) {
		t.Fatal("screen not on at start")
	}
	s.Update(now.Add(30 * time.Second))
	if !lit(p) {
		t.Fatal("screen off before the timeout")
	}
	s.Update(now.Add(61 * time.Second))
	if lit(p) {
		t.Fatal("screen still on after the timeout")
	}
	s.Event(KeyDisplayToggle, true, now.Add(70*time.Second))
	s.Update(now.Add(71 * time.Second))
	if !lit(p) {
		t.Fatal("toggle did not turn the screen back on")
	}
	s.Update(now.Add(140 * time.Second))
	if lit(p) {
		t.Fatal("timeout not applied again")
	}

	p2 := &fakePanel{}
	s2 := New(p2, Source{Status: func() Status { return Status{} }}, Options{Interval: time.Second, StartOff: true}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s2.Update(time.Now())
	if lit(p2) {
		t.Fatal("StartOff ignored")
	}
}
