package clock

import (
	"testing"
	"time"
	"unsafe"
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

func TestStepWallHelper(t *testing.T) {
	a := time.Now()
	b := stepWall(a, -2*time.Second)
	if b.Sub(a) != 0 || a.Round(0).Sub(b.Round(0)) != 2*time.Second {
		t.Fatalf("monotonic %v, wall %v", b.Sub(a), a.Round(0).Sub(b.Round(0)))
	}
}

func TestIgnoresWallClockStep(t *testing.T) {
	a := time.Now()
	if d := Micros(stepWall(a, -2*time.Second)) - Micros(a); d != 0 {
		t.Fatalf("a wall clock step moved the time base by %d us", d)
	}
}
