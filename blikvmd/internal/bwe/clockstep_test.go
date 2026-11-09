package bwe

import (
	"testing"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/clock/clocktest"
)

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
			at = clocktest.StepWall(at, -2*time.Second)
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
