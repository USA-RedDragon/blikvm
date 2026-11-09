package screen

import "time"

// Linux input key codes of the front buttons.
const (
	KeyInfo          = 358
	KeyDisplayToggle = 431
)

// Phase is the state of the reboot gesture on the info button.
type Phase int

// Phases.
const (
	Idle Phase = iota
	Pressed
	Holding
	Countdown
	Rebooting
)

func (p Phase) String() string {
	return [...]string{"idle", "pressed", "holding", "countdown", "rebooting"}[p]
}

// Action is what the screen must do after an event.
type Action int

// Actions.
const (
	ActToggle Action = iota + 1
	ActInfo
	ActHoldStart
	ActCountdown
	ActCancel
	ActReboot
	ActInfoClose
	ActInfoOff
)

// Timing are the button timings.
type Timing struct {
	Threshold time.Duration
	Hold      time.Duration
	Countdown time.Duration
	Info      time.Duration
}

// DefaultTiming returns the default timings: a press of 0.5 s starts the
// hold bar, which fills over 5 s, then a 5 s countdown runs before the
// reboot.
func DefaultTiming() Timing {
	return Timing{Threshold: 500 * time.Millisecond, Hold: 5 * time.Second, Countdown: 5 * time.Second, Info: 10 * time.Second}
}

// Buttons turns key events and time into actions. A short press of the
// info button shows the info view; holding it starts the reboot gesture.
// It is not safe for concurrent use.
type Buttons struct {
	T         Timing
	phase     Phase
	pressAt   time.Time
	phaseAt   time.Time
	infoUntil time.Time
	infoDown  bool
	infoShown bool
}

// Event handles a key press (down) or release.
func (b *Buttons) Event(code int, down bool, now time.Time) []Action {
	switch code {
	case KeyDisplayToggle:
		if !down {
			return nil
		}
		switch b.phase {
		case Countdown:
			b.phase = Idle
			return []Action{ActCancel}
		case Idle:
			if now.Before(b.infoUntil) {
				b.infoUntil = time.Time{}
				return []Action{ActInfoOff}
			}
			return []Action{ActToggle}
		case Pressed, Holding, Rebooting:
		}
	case KeyInfo:
		if down {
			b.infoDown = true
			switch b.phase {
			case Countdown:
				b.phase = Idle
				return []Action{ActCancel}
			case Idle:
				b.phase, b.pressAt = Pressed, now
				b.infoShown = now.Before(b.infoUntil)
			case Pressed, Holding, Rebooting:
			}
			return nil
		}
		if !b.infoDown {
			return nil
		}
		b.infoDown = false
		switch b.phase {
		case Pressed:
			if now.Sub(b.pressAt) >= b.T.Threshold {
				b.phase = Idle
				return []Action{ActCancel}
			}
			b.phase = Idle
			if b.infoShown {
				b.infoUntil = time.Time{}
				return []Action{ActInfoClose}
			}
			b.infoUntil = now.Add(b.T.Info)
			return []Action{ActInfo}
		case Holding:
			b.phase = Idle
			return []Action{ActCancel}
		case Idle, Countdown, Rebooting:
		}
	}
	return nil
}

// Tick advances the timers.
func (b *Buttons) Tick(now time.Time) []Action {
	switch b.phase {
	case Pressed:
		if now.Sub(b.pressAt) >= b.T.Threshold {
			b.phase, b.phaseAt = Holding, b.pressAt.Add(b.T.Threshold)
			b.infoUntil = time.Time{}
			return append([]Action{ActHoldStart}, b.Tick(now)...)
		}
	case Holding:
		if now.Sub(b.phaseAt) >= b.T.Hold {
			b.phase, b.phaseAt = Countdown, b.phaseAt.Add(b.T.Hold)
			return append([]Action{ActCountdown}, b.Tick(now)...)
		}
	case Countdown:
		if now.Sub(b.phaseAt) >= b.T.Countdown {
			b.phase, b.phaseAt = Rebooting, now
			return []Action{ActReboot}
		}
	case Idle, Rebooting:
	}
	return nil
}

// Reset returns to idle, for example after a dry-run reboot.
func (b *Buttons) Reset() { *b = Buttons{T: b.T} }

// Phase returns the current phase.
func (b *Buttons) Phase() Phase { return b.phase }

// InfoActive reports whether the info view should show. It stays up while
// the info button is down, so a press that closes it does not flash the
// status view first.
func (b *Buttons) InfoActive(now time.Time) bool {
	return (b.phase == Idle || b.phase == Pressed) && now.Before(b.infoUntil)
}

// HoldProgress returns how full the hold bar is, from 0 to 1.
func (b *Buttons) HoldProgress(now time.Time) float64 {
	if b.phase != Holding || b.T.Hold <= 0 {
		return 0
	}
	return min(1, max(0, float64(now.Sub(b.phaseAt))/float64(b.T.Hold)))
}

// CountdownLeft returns the whole seconds left in the countdown, rounded up.
func (b *Buttons) CountdownLeft(now time.Time) int {
	if b.phase != Countdown {
		return 0
	}
	left := b.T.Countdown - now.Sub(b.phaseAt)
	return int((left + time.Second - 1) / time.Second)
}

// Busy reports whether a view needs fast redraws.
func (b *Buttons) Busy() bool {
	return b.phase == Holding || b.phase == Countdown || b.phase == Pressed
}
