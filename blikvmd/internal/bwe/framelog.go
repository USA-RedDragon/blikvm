package bwe

import (
	"sort"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/clock"
)

// Arrival is a receiver report for one frame, in the receiver's clock
// (microseconds, any offset): when the frame header message arrived (the
// first bytes of the frame) and when the frame data message arrived (its
// last bytes).
type Arrival struct {
	Seq    uint32
	Header int64
	Frame  int64
}

type sentFrame struct {
	at    time.Time
	bytes int
}

// FrameLog keeps what the sender sent and turns receiver reports into a
// standing queue delay and a link rate.
//
// The header of a frame arrives after the base delay plus whatever was
// still queued ahead of it, so the smallest header delay of a report,
// minus the smallest seen recently, is the standing queue. It does not
// include the time the frame itself takes on the link, which grows with
// the bit rate and is not a queue. The gap between header and data
// arrival is that time, so bytes over the gap is the link rate.
//
// A key frame is several frames long; the frames right after it wait
// behind it on a link that runs near the bit rate. Frames sent before
// the key frame has drained (at the measured link rate, plus 100 ms) are
// left out of the queue estimate.
type FrameLog struct {
	sent      map[uint32]sentFrame
	tracker   DelayTracker
	exemptEnd time.Time
	rate      float64
	rates     RateWindow
}

// MinSampleBytes is the smallest frame whose transfer time is used as a
// link rate sample. The time from a frame's first to its last byte at the
// receiver is its transfer time plus the receiver's own delay in handling
// the second message, which can be several milliseconds in a busy
// browser; for a small frame that delay is most of the gap, and the sample
// says almost nothing about the link.
const MinSampleBytes = 8 << 10

// RateWindow keeps link rate samples of the last 2 s and returns a low
// percentile of them. A sample can come out far too high when the receiver
// reads the header and the data of a frame together from its socket buffer
// (it was busy), and somewhat low when the receiver is slow to handle the
// data message; the 25th percentile of at least 5 samples is robust to
// the first, follows a drop of the link within a second, and errs on the
// safe side of the second (the controller does not let a low reading hold
// the estimate below what the link carried).
type RateWindow struct {
	s []rateSample
}

type rateSample struct {
	t time.Time
	r float64
}

// Add records samples taken at now and returns the window's rate, or 0
// while it has fewer than 5 samples.
func (w *RateWindow) Add(now time.Time, rates ...float64) float64 {
	for _, r := range rates {
		w.s = append(w.s, rateSample{now, r})
	}
	cut := 0
	for cut < len(w.s) && now.Sub(w.s[cut].t) > 2*time.Second {
		cut++
	}
	w.s = w.s[cut:]
	if len(w.s) < 5 {
		return 0
	}
	v := make([]float64, len(w.s))
	for i, x := range w.s {
		v[i] = x.r
	}
	sort.Float64s(v)
	return v[len(v)/4]
}

// Sent records a frame when its header is written.
func (l *FrameLog) Sent(seq uint32, at time.Time, bytes int, key bool) {
	if l.sent == nil {
		l.sent = map[uint32]sentFrame{}
	}
	l.sent[seq] = sentFrame{at: at, bytes: bytes}
	if key {
		drain := 200 * time.Millisecond
		if l.rate > 0 {
			drain = time.Duration(float64(bytes*8)/l.rate*float64(time.Second)) + 100*time.Millisecond
		}
		l.exemptEnd = at.Add(drain)
	}
	for s, f := range l.sent {
		if at.Sub(f.at) > 10*time.Second {
			delete(l.sent, s)
		}
	}
}

// Drift returns the delay drift the queue estimate removes, in seconds
// per second.
func (l *FrameLog) Drift() float64 { return l.tracker.Drift() }

// Report applies a receiver report received at now. It returns the
// standing queue delay (valid if ok), the median link rate of this report
// and the conservative rate of the last 2 s (each 0 if unknown).
func (l *FrameLog) Report(now time.Time, arr []Arrival) (queue time.Duration, ok bool, rate, robust float64) {
	minDelay := int64(1 << 62)
	var rates []float64
	for _, a := range arr {
		f, found := l.sent[a.Seq]
		if !found {
			continue
		}
		delete(l.sent, a.Seq)
		if gap := a.Frame - a.Header; gap >= 1000 && f.bytes >= MinSampleBytes {
			rates = append(rates, float64(f.bytes*8)/(float64(gap)/1e6))
		}
		if f.at.Before(l.exemptEnd) {
			continue
		}
		minDelay = min(minDelay, a.Header-clock.Micros(f.at))
		ok = true
	}
	if len(rates) > 0 {
		sorted := append([]float64(nil), rates...)
		sort.Float64s(sorted)
		rate = sorted[len(sorted)/2]
	}
	if r := l.rates.Add(now, rates...); r > 0 {
		robust = r
		l.rate = r
	}
	if !ok {
		return 0, false, rate, robust
	}
	return l.tracker.Add(now, time.Duration(minDelay)*time.Microsecond), true, rate, robust
}
