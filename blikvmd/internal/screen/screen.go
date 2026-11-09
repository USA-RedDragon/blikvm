package screen

import (
	"bytes"
	"context"
	"image"
	"log/slog"
	"time"
)

// Panel is the display hardware.
type Panel interface {
	Size() (w, h, stride int)
	Write(frame []byte) error
	SetBacklight(on bool) error
}

// Source supplies what the views show.
type Source struct {
	// Status returns the normal status page.
	Status func() Status
	// Setup returns the setup view and true while no password is set.
	Setup func() (SetupView, bool)
	// Address returns the IPv4 address and the web UI URL.
	Address func() (ip, url string)
}

// Reboot modes.
const (
	RebootEnabled  = "enabled"
	RebootDryRun   = "dry-run"
	RebootDisabled = "disabled"
)

// Options configures the screen.
type Options struct {
	Rotation int
	Interval time.Duration
	Timing   Timing
	// SetupWake turns the setup view back on this long after the toggle
	// button turned it off.
	SetupWake time.Duration
	// RebootMode is RebootEnabled, RebootDryRun or RebootDisabled.
	RebootMode string
	// Reboot reboots the system. It is called once, from its own goroutine.
	Reboot func() error
	// Timeout turns the status view off this long after the last button
	// press; 0 never does.
	Timeout time.Duration
	// StartOff starts with the screen switched off.
	StartOff bool
}

type keyEvent struct {
	code int
	down bool
}

type view int

const (
	viewStatus view = iota
	viewSetup
	viewInfo
	viewHold
	viewCountdown
	viewRebooting
)

// Screen draws the current view and handles the front buttons. The setup
// view is the default while no password is set; the info, hold and
// countdown views turn the backlight on even if the toggle button turned
// it off.
type Screen struct {
	panel Panel
	src   Source
	opt   Options
	log   *slog.Logger

	events chan keyEvent
	poke   chan struct{}

	buttons   Buttons
	userOn    bool
	offAt     time.Time
	lastKey   time.Time
	setupCode string
	lit       bool
	litKnown  bool
	rebootEnd time.Time
	prev      []byte
	Frames    int
}

// New returns a screen. It starts switched on unless opt.StartOff is set.
func New(p Panel, src Source, opt Options, log *slog.Logger) *Screen {
	if opt.Timing == (Timing{}) {
		opt.Timing = DefaultTiming()
	}
	if opt.SetupWake <= 0 {
		opt.SetupWake = 30 * time.Second
	}
	if opt.RebootMode == "" {
		opt.RebootMode = RebootDisabled
	}
	return &Screen{panel: p, src: src, opt: opt, log: log, buttons: Buttons{T: opt.Timing},
		events: make(chan keyEvent, 16), poke: make(chan struct{}, 1), userOn: !opt.StartOff, lastKey: time.Now()}
}

// Key passes a front button press or release to the screen.
func (s *Screen) Key(code int, down bool) {
	select {
	case s.events <- keyEvent{code, down}:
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

func (s *Screen) handle(acts []Action, now time.Time) {
	for _, a := range acts {
		switch a {
		case ActToggle:
			s.userOn = !s.userOn
			s.offAt = now
			s.log.Info("screen toggled", "on", s.userOn)
		case ActInfo:
			s.log.Info("showing the address view")
		case ActInfoClose:
			s.log.Info("address view closed")
		case ActInfoOff:
			s.userOn = false
			s.offAt = now
			s.log.Info("address view closed and screen toggled", "on", false)
		case ActHoldStart:
			if s.opt.RebootMode == RebootDisabled {
				s.buttons.Reset()
				s.log.Info("long press ignored: reboot from the front button is disabled")
				continue
			}
			s.log.Info("reboot button held: keep holding to reboot")
		case ActCountdown:
			s.log.Info("reboot countdown started", "seconds", int(s.opt.Timing.Countdown/time.Second))
		case ActCancel:
			s.log.Info("reboot cancelled")
		case ActReboot:
			if s.opt.RebootMode != RebootEnabled || s.opt.Reboot == nil {
				s.log.Warn("reboot requested from the front button; dry run, not rebooting")
				s.rebootEnd = now.Add(3 * time.Second)
				continue
			}
			s.log.Warn("rebooting from the front button")
			go func() {
				if err := s.opt.Reboot(); err != nil {
					s.log.Error("reboot failed", "err", err)
				}
			}()
			s.rebootEnd = now.Add(2 * time.Minute)
		}
	}
}

// Event handles one key event at time now.
func (s *Screen) Event(code int, down bool, now time.Time) {
	s.lastKey = now
	s.handle(s.buttons.Event(code, down, now), now)
}

func (s *Screen) current(now time.Time) (view, SetupView, bool) {
	s.handle(s.buttons.Tick(now), now)
	if s.buttons.Phase() == Rebooting && !s.rebootEnd.IsZero() && !now.Before(s.rebootEnd) {
		s.buttons.Reset()
		s.rebootEnd = time.Time{}
	}
	setup, inSetup := SetupView{}, false
	if s.src.Setup != nil {
		setup, inSetup = s.src.Setup()
	}
	switch {
	case s.buttons.Phase() == Holding:
		return viewHold, setup, inSetup
	case s.buttons.Phase() == Countdown:
		return viewCountdown, setup, inSetup
	case s.buttons.Phase() == Rebooting:
		return viewRebooting, setup, inSetup
	case s.buttons.InfoActive(now):
		return viewInfo, setup, inSetup
	case inSetup:
		return viewSetup, setup, inSetup
	}
	return viewStatus, setup, inSetup
}

func (s *Screen) render(v view, setup SetupView, now time.Time, w, h int) *image.RGBA {
	switch v {
	case viewSetup:
		return RenderSetup(setup, w, h)
	case viewInfo:
		ip, url := "", ""
		if s.src.Address != nil {
			ip, url = s.src.Address()
		}
		return RenderInfo(ip, url, w, h)
	case viewHold:
		return RenderHold(s.buttons.HoldProgress(now), w, h)
	case viewCountdown:
		return RenderCountdown(s.buttons.CountdownLeft(now), w, h)
	case viewRebooting:
		return RenderRebooting(s.opt.RebootMode != RebootEnabled || s.opt.Reboot == nil, w, h)
	case viewStatus:
	}
	return Render(s.src.Status(), w, h)
}

// Update draws the view for time now and sets the backlight. It returns
// how long to wait before the next update.
func (s *Screen) Update(now time.Time) time.Duration {
	v, setup, inSetup := s.current(now)
	if inSetup {
		if !s.userOn && (setup.Code != s.setupCode || now.Sub(s.offAt) >= s.opt.SetupWake) {
			s.userOn = true
			s.log.Info("screen turned back on to show the setup code")
		}
		s.setupCode = setup.Code
	} else {
		s.setupCode = ""
		if s.userOn && s.opt.Timeout > 0 && v == viewStatus && now.Sub(s.lastKey) >= s.opt.Timeout {
			s.userOn = false
			s.offAt = now
			s.log.Info("screen turned off after the timeout", "timeout", s.opt.Timeout)
		}
	}
	lit := s.userOn || v != viewStatus && v != viewSetup
	if !s.litKnown || lit != s.lit {
		if err := s.panel.SetBacklight(lit); err != nil {
			s.log.Warn("screen backlight", "err", err)
		}
		s.lit, s.litKnown = lit, true
		s.prev = nil
	}
	if lit {
		if err := s.draw(v, setup, now); err != nil {
			s.log.Warn("screen draw failed", "err", err)
		}
	}
	switch {
	case s.buttons.Busy() || s.buttons.Phase() == Rebooting:
		return 100 * time.Millisecond
	case v != viewStatus:
		return time.Second
	}
	return s.opt.Interval
}

func (s *Screen) draw(v view, setup SetupView, now time.Time) error {
	w, h, stride := s.panel.Size()
	lw, lh := w, h
	if s.opt.Rotation == 90 || s.opt.Rotation == 270 {
		lw, lh = h, w
	}
	frame := ToRGB565(s.render(v, setup, now, lw, lh), s.opt.Rotation, stride)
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

// Draw renders and writes the current view now.
func (s *Screen) Draw() error {
	now := time.Now()
	v, setup, _ := s.current(now)
	return s.draw(v, setup, now)
}

// Run updates the screen until ctx ends.
func (s *Screen) Run(ctx context.Context) {
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.poke:
		case ev := <-s.events:
			s.Event(ev.code, ev.down, time.Now())
		}
		t.Stop()
		t.Reset(s.Update(time.Now()))
	}
}
