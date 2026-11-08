package screen

import (
	"bytes"
	"context"
	"log/slog"
	"time"
)

// Panel is the display hardware.
type Panel interface {
	Size() (w, h, stride int)
	Write(frame []byte) error
	SetBacklight(on bool) error
}

// Screen redraws the status page periodically and toggles on button presses.
type Screen struct {
	panel    Panel
	status   func() Status
	rotation int
	interval time.Duration
	log      *slog.Logger

	toggle chan struct{}
	poke   chan struct{}
	on     bool
	prev   []byte
	Frames int
}

// New returns a screen. It starts switched on.
func New(p Panel, status func() Status, rotation int, interval time.Duration, log *slog.Logger) *Screen {
	return &Screen{panel: p, status: status, rotation: rotation, interval: interval, log: log,
		toggle: make(chan struct{}, 1), poke: make(chan struct{}, 1), on: true}
}

// Toggle switches the screen on or off.
func (s *Screen) Toggle() {
	select {
	case s.toggle <- struct{}{}:
	default:
	}
}

// Poke asks for a redraw soon, for example after a state change.
func (s *Screen) Poke() {
	select {
	case s.poke <- struct{}{}:
	default:
	}
}

// Draw renders and writes one frame if it differs from the last one.
func (s *Screen) Draw() error {
	w, h, stride := s.panel.Size()
	lw, lh := w, h
	if s.rotation == 90 || s.rotation == 270 {
		lw, lh = h, w
	}
	frame := ToRGB565(Render(s.status(), lw, lh), s.rotation, stride)
	if bytes.Equal(frame, s.prev) {
		return nil
	}
	if err := s.panel.Write(frame); err != nil {
		return err
	}
	s.prev = frame
	s.Frames++
	return nil
}

// Run draws until ctx ends, then turns the backlight off.
func (s *Screen) Run(ctx context.Context) {
	if err := s.panel.SetBacklight(true); err != nil {
		s.log.Warn("screen backlight", "err", err)
	}
	t := time.NewTicker(s.interval)
	defer t.Stop()
	redraw := func() {
		if !s.on {
			return
		}
		if err := s.Draw(); err != nil {
			s.log.Warn("screen draw failed", "err", err)
		}
	}
	redraw()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			redraw()
		case <-s.poke:
			redraw()
		case <-s.toggle:
			s.on = !s.on
			s.log.Info("screen toggled", "on", s.on)
			if err := s.panel.SetBacklight(s.on); err != nil {
				s.log.Warn("screen backlight", "err", err)
			}
			s.prev = nil
			redraw()
		}
	}
}

// On reports whether the screen is on. Only safe from the Run goroutine or after it ends.
func (s *Screen) On() bool { return s.on }
