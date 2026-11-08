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

func TestScreenSkipsUnchanged(t *testing.T) {
	p := &fakePanel{}
	st := sample()
	s := New(p, func() Status { return st }, 270, 1e9, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for i := 0; i < 3; i++ {
		if err := s.Draw(); err != nil {
			t.Fatal(err)
		}
	}
	if len(p.frames) != 1 || len(p.frames[0]) != 240*480 {
		t.Fatalf("%d frames written", len(p.frames))
	}
	st.Viewers = 3
	s.Draw()
	if len(p.frames) != 2 {
		t.Fatal("change not written")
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
