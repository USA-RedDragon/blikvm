package bwe

import "time"

// SentWindow is how far back SentMeter looks.
const SentWindow = time.Second

// SentMeter measures the rate a sender sent at over the last SentWindow.
// The time between two receiver reports is too short for this: it holds
// one to three frames, so one large frame reads several times the mean
// and a window of skipped frames reads almost nothing.
type SentMeter struct {
	s     []sentBytes
	sum   int
	start time.Time
}

type sentBytes struct {
	t time.Time
	n int
}

// Add records n bytes sent at now.
func (m *SentMeter) Add(now time.Time, n int) {
	if m.start.IsZero() {
		m.start = now
	}
	m.s = append(m.s, sentBytes{now, n})
	m.sum += n
}

// Rate returns the rate in bit/s over the last SentWindow before now, or
// over the time since the first Add if that is shorter (but at least
// 200 ms, so the first frame alone does not read as a huge rate).
func (m *SentMeter) Rate(now time.Time) float64 {
	cut := 0
	for cut < len(m.s) && now.Sub(m.s[cut].t) >= SentWindow {
		m.sum -= m.s[cut].n
		cut++
	}
	m.s = m.s[cut:]
	if m.start.IsZero() {
		return 0
	}
	span := min(max(now.Sub(m.start), SentWindow/5), SentWindow).Seconds()
	if span <= 0 {
		return 0
	}
	return float64(m.sum*8) / span
}
