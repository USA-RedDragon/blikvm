package audio

import (
	"math"
	"math/rand/v2"
	"sync/atomic"
	"time"
)

// FakeSource is a capture stand-in for tests and the UI demo. It produces
// a quiet tone in real time and, at the start of every wall clock second,
// a 5 ms burst at 2 kHz (a click), so a test can find the click in the browser's output
// and compare it with the video's capture times. PPM makes the fake clock
// run fast or slow against the wall clock, like a capture chip whose
// crystal differs from the browser's.
type FakeSource struct {
	Rate, Channels int
	// Period is the number of frames per Read.
	Period int
	// PPM is the clock error of the fake device in parts per million.
	PPM float64
	// Tone is the amplitude of the 440 Hz tone, 0 to 1.
	Tone float64
	// Jitter adds up to this much random error to the reported capture
	// times, as a USB audio driver's period timestamps have.
	Jitter time.Duration

	start   time.Time
	n       int64
	stopped atomic.Bool
	sleep   func(time.Duration)
	now     func() time.Time
}

// NewFakeSource returns a 48 kHz stereo fake with 5 ms reads.
func NewFakeSource() *FakeSource {
	return &FakeSource{Rate: 48000, Channels: 2, Period: 240, Tone: 0.05, sleep: time.Sleep, now: time.Now}
}

// ClickAt reports whether frame time t falls in a click: the first 5 ms
// of each wall clock second.
func ClickAt(t time.Time) bool { return t.Nanosecond() < int(5*time.Millisecond) }

// Read implements Source.
func (f *FakeSource) Read(buf []int16) (int, time.Time, error) {
	if f.stopped.Load() {
		return 0, time.Time{}, errStopped
	}
	if f.start.IsZero() {
		f.start = f.now()
	}
	k := min(len(buf)/f.Channels, f.Period)
	rate := float64(f.Rate) * (1 + f.PPM/1e6)
	due := f.start.Add(time.Duration(float64(f.n+int64(k)) / rate * float64(time.Second)))
	if d := due.Sub(f.now()); d > 0 {
		f.sleep(d)
	}
	at := f.start.Add(time.Duration(float64(f.n) / rate * float64(time.Second)))
	for i := range k {
		t := at.Add(time.Duration(float64(i) / rate * float64(time.Second)))
		v := f.Tone * math.Sin(2*math.Pi*440*float64(f.n+int64(i))/float64(f.Rate))
		if ClickAt(t) {
			v = 0.8 * math.Sin(2*math.Pi*2000*float64(t.Nanosecond())/1e9)
		}
		s := int16(v * 32767)
		for c := range f.Channels {
			buf[i*f.Channels+c] = s
		}
	}
	f.n += int64(k)
	if f.Jitter > 0 {
		at = at.Add(time.Duration(rand.Int64N(int64(2*f.Jitter))) - f.Jitter) //nolint:gosec // simulated timestamp jitter, not a secret
	}
	return k, at, nil
}

type stoppedError struct{}

func (stoppedError) Error() string { return "audio: fake source stopped" }

var errStopped error = stoppedError{}

// Stop implements Source.
func (f *FakeSource) Stop() { f.stopped.Store(true) }

// Close implements Source.
func (f *FakeSource) Close() error { f.Stop(); return nil }
