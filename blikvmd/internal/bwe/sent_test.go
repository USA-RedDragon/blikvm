package bwe

import (
	"math"
	"testing"
	"time"
)

func TestSentMeter(t *testing.T) {
	var m SentMeter
	t0 := time.Unix(1000, 0)
	if r := m.Rate(t0); r != 0 {
		t.Fatalf("empty meter %v", r)
	}
	m.Add(t0, 25_000)
	if r := m.Rate(t0.Add(time.Millisecond)); r != 1_000_000 {
		t.Fatalf("first frame reads %v bit/s, want it over 200 ms", r)
	}
	// 30 fps at 6 Mbit/s with a 100 KB frame every second.
	at := t0
	for i := 1; i < 120; i++ {
		at = t0.Add(time.Duration(i) * time.Second / 30)
		n := 25_000
		if i%30 == 0 {
			n = 100_000
		}
		m.Add(at, n)
	}
	for _, d := range []time.Duration{0, 5 * time.Millisecond, 20 * time.Millisecond} {
		want := float64((29*25_000 + 100_000) * 8)
		if r := m.Rate(at.Add(d)); math.Abs(r-want)/want > 0.04 {
			t.Errorf("%v after the last frame: %v bit/s, want about %v", d, r, want)
		}
	}
	if r := m.Rate(at.Add(2 * time.Second)); r != 0 {
		t.Errorf("2 s after the last frame: %v bit/s", r)
	}
}
