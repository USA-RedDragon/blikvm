package bwe

import (
	"sort"
	"time"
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

// Report applies a receiver report received at now. It returns the
// standing queue delay (valid if ok) and the link rate measured in the
// report (0 if none).
func (l *FrameLog) Report(now time.Time, arr []Arrival) (queue time.Duration, ok bool, rate float64) {
	minDelay := int64(1 << 62)
	var rates []float64
	for _, a := range arr {
		f, found := l.sent[a.Seq]
		if !found {
			continue
		}
		delete(l.sent, a.Seq)
		if gap := a.Frame - a.Header; gap >= 1000 {
			rates = append(rates, float64(f.bytes*8)/(float64(gap)/1e6))
		}
		if f.at.Before(l.exemptEnd) {
			continue
		}
		minDelay = min(minDelay, a.Header-f.at.UnixMicro())
		ok = true
	}
	if len(rates) > 0 {
		sort.Float64s(rates)
		rate = rates[len(rates)/2]
		l.rate = rate
	}
	if !ok {
		return 0, false, rate
	}
	return l.tracker.Add(now, time.Duration(minDelay)*time.Microsecond), true, rate
}
