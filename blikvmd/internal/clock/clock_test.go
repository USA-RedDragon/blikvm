package clock

import (
	"testing"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/clock/clocktest"
)

func TestWallTimeMapsToItself(t *testing.T) {
	for _, us := range []int64{0, 1_700_000_000_123_456, -5} {
		if got := Micros(time.UnixMicro(us)); got != us {
			t.Fatalf("Micros(UnixMicro(%d)) = %d", us, got)
		}
	}
}

func TestFollowsMonotonic(t *testing.T) {
	a := time.Now()
	b := a.Add(1500 * time.Millisecond)
	if d := Micros(b) - Micros(a); d != 1_500_000 {
		t.Fatalf("difference %d us, want 1500000", d)
	}
	if d := Micros(a) - a.UnixMicro(); d < -1000 || d > 1000 {
		t.Fatalf("process time base is %d us off the wall clock", d)
	}
}

func TestStepWall(t *testing.T) {
	a := time.Now()
	b := clocktest.StepWall(a, -2*time.Second)
	if b.Sub(a) != 0 || a.Round(0).Sub(b.Round(0)) != 2*time.Second {
		t.Fatalf("monotonic %v, wall %v", b.Sub(a), a.Round(0).Sub(b.Round(0)))
	}
}

func TestIgnoresWallClockStep(t *testing.T) {
	a := time.Now()
	if d := Micros(clocktest.StepWall(a, -2*time.Second)) - Micros(a); d != 0 {
		t.Fatalf("a wall clock step moved the time base by %d us", d)
	}
}
