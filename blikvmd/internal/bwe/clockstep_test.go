package bwe

import (
	"testing"
	"time"
	"unsafe"
)

// stepWall returns t with its wall clock reading moved by d and its
// monotonic reading kept, which is what time.Now returns after the system
// clock is stepped by d. It relies on the layout of time.Time: the wall
// field holds the seconds since 1885 in bits 30 to 62 when bit 63 says a
// monotonic reading is present.
func stepWall(t time.Time, d time.Duration) time.Time {
	type layout struct {
		wall uint64
		ext  int64
		loc  *time.Location
	}
	p := (*layout)(unsafe.Pointer(&t))
	if p.wall&(1<<63) == 0 || d%time.Second != 0 {
		panic("stepWall needs a monotonic reading and whole seconds")
	}
	p.wall = uint64(int64(p.wall) + int64(d/time.Second)<<30)
	return t
}

func TestWallClockStepIsNotQueue(t *testing.T) {
	var l FrameLog
	mono := time.Now()
	recv := int64(5_000_000_000)
	stepAt := 5 * time.Second
	var maxQ time.Duration
	var seq uint32
	for el := time.Duration(0); el < 15*time.Second; el += 33 * time.Millisecond {
		at := mono.Add(el)
		if el >= stepAt {
			at = stepWall(at, -2*time.Second)
		}
		seq++
		l.Sent(seq, at, 20000, false)
		hdr := recv + (el + 10*time.Millisecond).Microseconds()
		q, ok, _, _ := l.Report(mono.Add(el), []Arrival{{Seq: seq, Header: hdr, Frame: hdr + 2000}})
		if ok && el >= stepAt {
			maxQ = max(maxQ, q)
		}
	}
	if maxQ > 100*time.Millisecond {
		t.Fatalf("a 2 s wall clock step reads as a %v queue", maxQ)
	}
}
