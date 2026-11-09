//go:build cgo && linux

package alsa

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// TestNullCapture opens alsa-lib's null PCM with the setup that the hw
// device gets and reads from it.
func TestNullCapture(t *testing.T) {
	c, err := openNull(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if p, b := c.Params(); p != 240 || b != 4800 {
		t.Fatalf("period %d buffer %d, want 240 and 4800", p, b)
	}
	buf := make([]int16, 2*480)
	var last time.Time
	for range 5 {
		n, at, err := c.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		if n <= 0 || n > 480 {
			t.Fatalf("read %d frames", n)
		}
		if !strings.Contains(at.String(), " m=") {
			t.Fatalf("capture time %v has no monotonic reading", at)
		}
		if d := time.Since(at); d < 0 || d > time.Second {
			t.Fatalf("capture time %v ago", d)
		}
		if at.Before(last.Add(-time.Second)) {
			t.Fatalf("capture time went back from %v to %v", last, at)
		}
		last = at
	}
	c.Stop()
	if _, _, err := c.Read(buf); !errors.Is(err, ErrClosed) {
		t.Fatalf("read after Stop: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Read(buf); !errors.Is(err, ErrClosed) {
		t.Fatalf("read after Close: %v", err)
	}
}

func TestNullCaptureRefusesBadConfig(t *testing.T) {
	if _, err := openNull(Config{BufferFrames: 1 << 40}); err == nil {
		t.Fatal("out of range buffer accepted")
	}
}

func TestOpenCaptureRefusesBadNodes(t *testing.T) {
	if _, err := OpenCapture("/dev/snd/pcmC0D0p", Config{}); err == nil || !strings.Contains(err.Error(), "not an ALSA") {
		t.Fatalf("playback node: %v", err)
	}
	if _, err := OpenCapture("/dev/snd/pcmC31D99c", Config{}); err == nil {
		t.Fatal("opened a missing device")
	}
	if _, err := EnableCaptureSwitches("/dev/snd/pcmC0D0c"); err == nil {
		t.Fatal("took a PCM node for a control node")
	}
}
