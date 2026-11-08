// Package atx presses the power and reset buttons and reads the LEDs.
package atx

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// Output is a button line. High means pressed.
type Output interface {
	Set(pressed bool) error
	Close() error
}

// Input is an LED line. High means lit.
type Input interface {
	Get() (bool, error)
	Close() error
}

// Lines are the four ATX lines. Any of them may be nil.
type Lines struct {
	Power    Output
	Reset    Output
	PowerLED Input
	HDDLED   Input
}

// Action is a button action.
type Action string

// Actions.
const (
	PowerShort Action = "power"
	PowerLong  Action = "power-long"
	Reset      Action = "reset"
)

// Timings are the press durations.
type Timings struct {
	PowerShort time.Duration
	PowerLong  time.Duration
	Reset      time.Duration
}

// ErrBusy is returned while another press is in progress.
var ErrBusy = errors.New("atx: another button press is in progress")

// ErrUnavailable is returned when the line for an action is missing.
var ErrUnavailable = errors.New("atx: button not available")

// ErrUnknownAction is returned for an unknown action name.
var ErrUnknownAction = errors.New("atx: unknown action")

// State is the LED and button state.
type State struct {
	Enabled  bool   `json:"enabled"`
	Mode     string `json:"mode"`
	HasLEDs  bool   `json:"has_leds"`
	PowerLED bool   `json:"power_led"`
	HDDLED   bool   `json:"hdd_led"`
	Busy     bool   `json:"busy"`
	Error    string `json:"error,omitempty"`
}

// ATX drives the buttons. Only one press runs at a time.
type ATX struct {
	lines Lines
	t     Timings
	mode  string
	log   *slog.Logger

	mu     sync.Mutex
	busy   bool
	closed bool
	wg     sync.WaitGroup
	cancel context.CancelFunc
	ctx    context.Context
}

// New returns an ATX controller and drives both outputs low.
func New(lines Lines, t Timings, mode string, log *slog.Logger) *ATX {
	ctx, cancel := context.WithCancel(context.Background())
	a := &ATX{lines: lines, t: t, mode: mode, log: log, ctx: ctx, cancel: cancel}
	for _, o := range []Output{lines.Power, lines.Reset} {
		if o != nil {
			_ = o.Set(false)
		}
	}
	return a
}

func (a *ATX) duration(act Action) (Output, time.Duration, error) {
	switch act {
	case PowerShort:
		return a.lines.Power, a.t.PowerShort, nil
	case PowerLong:
		return a.lines.Power, a.t.PowerLong, nil
	case Reset:
		return a.lines.Reset, a.t.Reset, nil
	}
	return nil, 0, ErrUnknownAction
}

// Press starts the action and returns once the button is down. The release
// happens in the background after the configured duration.
func (a *ATX) Press(act Action) error {
	out, d, err := a.duration(act)
	if err != nil {
		return err
	}
	if out == nil {
		return ErrUnavailable
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return ErrUnavailable
	}
	if a.busy {
		a.mu.Unlock()
		return ErrBusy
	}
	a.busy = true
	a.wg.Add(1)
	a.mu.Unlock()
	a.log.Info("atx press", "action", act, "duration", d)
	if err := out.Set(true); err != nil {
		_ = out.Set(false)
		a.done()
		return err
	}
	go func() {
		defer a.done()
		t := time.NewTimer(d)
		select {
		case <-t.C:
		case <-a.ctx.Done():
			t.Stop()
		}
		if err := out.Set(false); err != nil {
			a.log.Error("atx release failed", "action", act, "err", err)
		}
	}()
	return nil
}

func (a *ATX) done() {
	a.mu.Lock()
	a.busy = false
	a.mu.Unlock()
	a.wg.Done()
}

// State reads the LEDs.
func (a *ATX) State() State {
	a.mu.Lock()
	s := State{Enabled: a.lines.Power != nil || a.lines.Reset != nil, Mode: a.mode, Busy: a.busy, HasLEDs: a.lines.PowerLED != nil}
	a.mu.Unlock()
	var errs []error
	if a.lines.PowerLED != nil {
		v, err := a.lines.PowerLED.Get()
		s.PowerLED = v
		errs = append(errs, err)
	}
	if a.lines.HDDLED != nil {
		v, err := a.lines.HDDLED.Get()
		s.HDDLED = v
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		s.Error = err.Error()
	}
	return s
}

// Close releases any held button, then closes the lines.
func (a *ATX) Close() error {
	a.mu.Lock()
	a.closed = true
	a.mu.Unlock()
	a.cancel()
	a.wg.Wait()
	var errs []error
	for _, o := range []Output{a.lines.Power, a.lines.Reset} {
		if o != nil {
			errs = append(errs, o.Set(false), o.Close())
		}
	}
	for _, i := range []Input{a.lines.PowerLED, a.lines.HDDLED} {
		if i != nil {
			errs = append(errs, i.Close())
		}
	}
	return errors.Join(errs...)
}

// DryRunOutput logs presses instead of touching hardware.
type DryRunOutput struct {
	Name string
	Log  *slog.Logger
	mu   sync.Mutex
	v    bool
}

// Set implements Output.
func (d *DryRunOutput) Set(p bool) error {
	d.mu.Lock()
	changed := d.v != p
	d.v = p
	d.mu.Unlock()
	if changed {
		d.Log.Info("atx dry-run: line not driven", "line", d.Name, "pressed", p)
	}
	return nil
}

// Close implements Output.
func (d *DryRunOutput) Close() error { return nil }
