// Package clocktest makes times that look like readings taken after a
// wall clock step, for tests.
package clocktest

import (
	"time"
	"unsafe"
)

// StepWall returns t with its wall clock reading moved by d (whole seconds)
// and its monotonic reading kept, which is what time.Now returns after the
// system clock is stepped by d. It relies on the layout of time.Time: the
// wall field holds the seconds since 1885 in bits 30 to 62 when bit 63 says
// a monotonic reading is present.
func StepWall(t time.Time, d time.Duration) time.Time {
	type layout struct {
		wall uint64
		ext  int64
		loc  *time.Location
	}
	p := (*layout)(unsafe.Pointer(&t))
	if p.wall&(1<<63) == 0 || d%time.Second != 0 {
		panic("StepWall needs a monotonic reading and whole seconds")
	}
	p.wall = uint64(int64(p.wall) + int64(d/time.Second)<<30) //nolint:gosec // wrapping add on the raw wall bits; d moves only the seconds field
	return t
}
