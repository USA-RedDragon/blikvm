//go:build !cgo || !linux

package alsa

import (
	"errors"
	"time"
)

var errNoCgo = errors.New("alsa: this build has no cgo, so it has no alsa-lib")

// Capture is an open capture stream; a build without cgo cannot open one.
type Capture struct{}

// OpenCapture needs alsa-lib; a build without cgo returns an error.
func OpenCapture(path string, _ Config) (*Capture, error) {
	var card, dev int
	if err := node(path, "pcmC%dD%dc", &card, &dev); err != nil {
		return nil, err
	}
	return nil, errNoCgo
}

// EnableCaptureSwitches needs alsa-lib; a build without cgo returns an
// error.
func EnableCaptureSwitches(string) ([]string, error) { return nil, errNoCgo }

// Read returns an error.
func (*Capture) Read([]int16) (int, time.Time, error) { return 0, time.Time{}, errNoCgo }

// Params returns zero sizes.
func (*Capture) Params() (period, buffer int) { return 0, 0 }

// Stop does nothing.
func (*Capture) Stop() {}

// Close does nothing.
func (*Capture) Close() error { return nil }
