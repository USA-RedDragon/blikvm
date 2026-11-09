package alsa

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefaults(t *testing.T) {
	var c Config
	c.defaults()
	if c != (Config{Channels: 2, Rate: 48000, PeriodFrames: 240, BufferFrames: 4800}) {
		t.Fatalf("defaults %+v, want 2 channels, 48000 Hz, 240 and 4800 frames", c)
	}
	c = Config{PeriodFrames: 3000}
	c.defaults()
	if c.BufferFrames != 6000 {
		t.Fatalf("buffer %d, want two periods", c.BufferFrames)
	}
}

func TestConfigOutOfRange(t *testing.T) {
	c := Config{BufferFrames: 1<<32 + 4800}
	c.defaults()
	if err := c.check(); err == nil || !strings.Contains(err.Error(), "4294972096 out of range") {
		t.Fatalf("err %v, want a range error instead of a buffer of 4800 frames", err)
	}
}

func TestCaptureTime(t *testing.T) {
	now := time.Now()
	mono := 100 * time.Second
	at := captureTime(now, mono, mono-time.Second, 4800, 48000)
	if d := now.Sub(at); d != 1100*time.Millisecond {
		t.Fatalf("a chunk of 100 ms ending 1 s ago starts %v ago, want 1.1 s", d)
	}
	if !strings.Contains(at.String(), " m=") {
		t.Fatalf("%v has no monotonic reading", at)
	}
	if d := now.Sub(captureTime(now, mono, 0, 240, 48000)); d != 5*time.Millisecond {
		t.Fatalf("without a timestamp the chunk starts %v ago, want one period", d)
	}
}

func TestStalled(t *testing.T) {
	var since time.Time
	now := time.Unix(1000, 0)
	if stalled(&since, now) || !since.Equal(now) {
		t.Fatal("the first wait counts as a stall")
	}
	if stalled(&since, now.Add(StallTimeout-time.Millisecond)) {
		t.Fatal("stalled before StallTimeout")
	}
	if !stalled(&since, now.Add(StallTimeout)) {
		t.Fatal("not stalled after StallTimeout")
	}
}

func TestNode(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pcmC3D1c"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "pcmC3D1c"), filepath.Join(dir, "hdmi")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		want []int
	}{
		{"/dev/snd/pcmC1D0c", []int{1, 0}},
		{"/dev/snd/pcmC12D3c", []int{12, 3}},
		{filepath.Join(dir, "hdmi"), []int{3, 1}},
		{"/dev/snd/pcmC1D0p", nil},
		{"/dev/snd/pcmC1c", nil},
		{"/dev/snd/pcmCxD0c", nil},
		{"/dev/snd/pcmC-1D0c", nil},
		{"/dev/snd/pcmC01D0c", nil},
		{"hw:1,0", nil},
	} {
		var card, dev int
		err := node(tc.path, "pcmC%dD%dc", &card, &dev)
		if tc.want == nil {
			if err == nil {
				t.Errorf("%s: got %d,%d, want an error", tc.path, card, dev)
			}
			continue
		}
		if err != nil || card != tc.want[0] || dev != tc.want[1] {
			t.Errorf("%s: got %d,%d %v, want %v", tc.path, card, dev, err, tc.want)
		}
	}
	var card int
	if err := node("/dev/snd/controlC4", "controlC%d", &card); err != nil || card != 4 {
		t.Errorf("controlC4: got %d %v", card, err)
	}
	if err := node("/dev/snd/controlCx", "controlC%d", &card); err == nil {
		t.Error("controlCx accepted")
	}
}

func TestFindCard(t *testing.T) {
	root := t.TempDir()
	mk := func(p, s string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, p), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := func(target, p string) {
		_ = os.MkdirAll(filepath.Join(root, target), 0o755)
		_ = os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o755)
		if err := os.Symlink(filepath.Join(root, target), filepath.Join(root, p)); err != nil {
			t.Fatal(err)
		}
	}
	mk("proc/asound/card0/id", "Codec\n")
	mk("proc/asound/card1/id", "MS2131\n")
	mk("proc/asound/card1/usbid", "345f:2131\n")
	mk("proc/asound/card2/id", "MS2131_1\n")
	mk("proc/asound/card2/usbid", "345f:2131\n")
	link("sys/devices/usb1/1-1/1-1:1.2", "sys/class/sound/card1/device")
	link("sys/devices/usb2/2-1/2-1:1.2", "sys/class/sound/card2/device")
	link("sys/devices/usb2/2-1/2-1:1.0", "sys/class/video4linux/video0/device")
	c, err := FindCard(root, "345F:2131", "/dev/video0")
	if err != nil || c.Index != 2 || c.Capture() != "/dev/snd/pcmC2D0c" || c.Control() != "/dev/snd/controlC2" {
		t.Fatalf("%+v %v", c, err)
	}
	if c, err := FindCard(root, "345f:2131", ""); err != nil || c.Index != 1 {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := FindCard(root, "1234:5678", ""); err == nil {
		t.Fatal("found a missing card")
	}
}
