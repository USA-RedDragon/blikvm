// Package alsa captures PCM audio from an ALSA capture device with
// alsa-lib through cgo: interleaved signed 16-bit capture with hardware
// timestamps, overrun recovery, and turning on the capture switches. A
// build without cgo keeps the card lookup but cannot open a device.
package alsa

import (
	"errors"
	"fmt"
	"math"
	"time"
)

// Config is the capture format. Zero fields get defaults: 2 channels,
// 48000 Hz, 240 frame periods (5 ms) and a 4800 frame buffer (100 ms).
type Config struct {
	Channels     int
	Rate         int
	PeriodFrames int
	BufferFrames int
}

func (c *Config) defaults() {
	if c.Channels <= 0 {
		c.Channels = 2
	}
	if c.Rate <= 0 {
		c.Rate = 48000
	}
	if c.PeriodFrames <= 0 {
		c.PeriodFrames = c.Rate / 200
	}
	if c.BufferFrames < 2*c.PeriodFrames {
		c.BufferFrames = max(2*c.PeriodFrames, c.Rate/10)
	}
}

func (c Config) check() error {
	for _, v := range []int{c.Channels, c.Rate, c.PeriodFrames, c.BufferFrames} {
		if v > math.MaxInt32 {
			return fmt.Errorf("alsa: config value %d out of range", v)
		}
	}
	return nil
}

// Errors from Read.
var (
	// ErrOverrun means frames were lost; the capture has restarted and the
	// next Read continues after a gap.
	ErrOverrun = errors.New("alsa: capture overrun")
	// ErrClosed means Stop or Close was called.
	ErrClosed = errors.New("alsa: capture closed")
	// ErrDisconnected means the device went away.
	ErrDisconnected = errors.New("alsa: device disconnected")
	// ErrStalled means no frames arrived for StallTimeout without an
	// error from the device.
	ErrStalled = errors.New("alsa: capture stalled")
)

// StallTimeout is how long Read waits for frames before it returns
// ErrStalled.
const StallTimeout = time.Second

// stalled starts the wait at *since on the first call and reports whether
// StallTimeout has passed since then.
func stalled(since *time.Time, now time.Time) bool {
	if since.IsZero() {
		*since = now
	}
	return now.Sub(*since) >= StallTimeout
}

// captureTime returns when the first of n frames was captured. ts is
// the CLOCK_MONOTONIC hardware timestamp after the newest frame (0 if the
// device gives none), and now and mono are the wall clock and
// CLOCK_MONOTONIC read at the same moment. The result keeps the monotonic
// reading of now, so a later wall clock step does not move it.
func captureTime(now time.Time, mono, ts time.Duration, n, rate int) time.Time {
	if ts == 0 {
		ts = mono
	}
	return now.Add(ts - mono - time.Duration(n)*time.Second/time.Duration(rate))
}
