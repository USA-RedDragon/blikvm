// Package clock is the time base for the timestamps that blikvmd sends to
// clients and for one-way delay estimates: the wall clock when the process
// started plus the monotonic time since then. It reads like Unix time, but
// a step of the wall clock (ntpd at boot, a manual date) does not move it,
// so a step does not look like a queue on the link or a jump in the RTP
// timestamps.
package clock

import "time"

//nolint:gochecknoglobals // the process time base is fixed once at start
var (
	epoch     = time.Now()
	epochNano = epoch.UnixNano()
)

// Nanos returns t on the process time base in nanoseconds. A time without
// a monotonic reading (for example one built with time.Unix) maps to its
// wall clock value.
func Nanos(t time.Time) int64 { return epochNano + int64(t.Sub(epoch)) }

// Micros returns t on the process time base in microseconds.
func Micros(t time.Time) int64 { return floorDiv(Nanos(t), 1000) }

// NowMicros returns the current time on the process time base in
// microseconds.
func NowMicros() int64 { return Micros(time.Now()) }

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}
