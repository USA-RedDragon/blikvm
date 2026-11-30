package hid

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ReportWriter sends one input report to the host. Implementations must not
// block for long. Dropping a report when the host does not read is fine
// for the state it carries (keys, buttons, position), but the relative
// fields (AbsMouseDeltas, RelMouseDeltas) are changes and must be added to
// a later report instead.
type ReportWriter interface {
	WriteReport(r []byte) error
}

// LEDs is the keyboard LED state set by the host.
type LEDs struct {
	Num    bool `json:"num"`
	Caps   bool `json:"caps"`
	Scroll bool `json:"scroll"`
}

// ParseLEDs decodes a keyboard output report.
func ParseLEDs(b byte) LEDs {
	return LEDs{Num: b&LEDNumLock != 0, Caps: b&LEDCapsLock != 0, Scroll: b&LEDScrollLock != 0}
}

// Waker wakes a host that suspended the USB bus. Wake must return at once.
type Waker interface {
	Wake()
}

// ErrPasteBusy is returned when a paste is already running.
var ErrPasteBusy = errors.New("a paste is already running")

// ErrPasteLost is returned when the keyboard dropped reports during a
// paste, for example because the host was asleep, so some characters did
// not arrive.
var ErrPasteLost = errors.New("some keystrokes did not reach the host (is it asleep?); paste again when it is awake")

// dropCounter is a ReportWriter that counts the reports it could not
// deliver.
type dropCounter interface{ Drops() uint64 }

func (c *Controller) kbdDrops() uint64 {
	if d, ok := c.kbdW.(dropCounter); ok {
		return d.Drops()
	}
	return 0
}

// Controller holds the keyboard and mouse state shared by all clients.
type Controller struct {
	kbdW, absW, relW ReportWriter
	pasteDelay       time.Duration
	waker            Waker

	mu      sync.Mutex
	kbd     Keyboard
	absBtn  byte
	absX    int
	absY    int
	absSeen bool
	relBtn  byte
	pasting bool

	ledMu   sync.Mutex
	leds    LEDs
	ledSubs map[chan LEDs]struct{}
}

// NewController returns a controller. relW may be nil.
func NewController(kbd, abs, rel ReportWriter, pasteDelay time.Duration) *Controller {
	return &Controller{kbdW: kbd, absW: abs, relW: rel, pasteDelay: pasteDelay, ledSubs: map[chan LEDs]struct{}{}}
}

// SetWaker sets what wakes a sleeping host. Key presses, button presses,
// wheel turns and pastes call it, never with the controller lock held;
// pointer motion does not, so that moving the pointer over the video does
// not wake the host. Call it before the controller is used.
func (c *Controller) SetWaker(w Waker) { c.waker = w }

func (c *Controller) wake() {
	if c.waker != nil {
		c.waker.Wake()
	}
}

// HasRelative reports whether a relative mouse is configured.
func (c *Controller) HasRelative() bool { return c.relW != nil }

func (c *Controller) sendKbd() error {
	r := c.kbd.Report()
	return c.kbdW.WriteReport(r[:])
}

// Key presses or releases the key with the given KeyboardEvent.code.
func (c *Controller) Key(code string, down bool) error {
	u, ok := Usage(code)
	if !ok {
		return nil
	}
	if down {
		c.wake()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var changed bool
	if down {
		changed = c.kbd.Press(u)
	} else {
		changed = c.kbd.Release(u)
	}
	if !changed {
		return nil
	}
	return c.sendKbd()
}

// AbsMove moves the absolute pointer, keeping the current buttons.
func (c *Controller) AbsMove(x, y int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.absX, c.absY, c.absSeen = x, y, true
	r := AbsReport(c.absBtn, x, y, 0, 0)
	return c.absW.WriteReport(r[:])
}

// AbsButtons sets the absolute pointer buttons at the current position.
func (c *Controller) AbsButtons(b byte) error {
	c.mu.Lock()
	if b == c.absBtn {
		c.mu.Unlock()
		return nil
	}
	pressed := b&^c.absBtn != 0
	c.absBtn = b
	r := AbsReport(b, c.absX, c.absY, 0, 0)
	err := c.absW.WriteReport(r[:])
	c.mu.Unlock()
	if pressed {
		c.wake()
	}
	return err
}

// Wheel scrolls by dy (positive is up) and dx (positive is right).
func (c *Controller) Wheel(dy, dx int) error {
	c.wake()
	c.mu.Lock()
	defer c.mu.Unlock()
	r := AbsReport(c.absBtn, c.absX, c.absY, dy, dx)
	return c.absW.WriteReport(r[:])
}

// MaxRelMove bounds each axis of one RelMove call, so that a client
// cannot hold the controller for long with a huge move.
const MaxRelMove = 4096

// RelMove moves the relative mouse. Large moves are split into steps.
func (c *Controller) RelMove(dx, dy int, buttons byte) error {
	if c.relW == nil {
		return nil
	}
	dx, dy = max(-MaxRelMove, min(dx, MaxRelMove)), max(-MaxRelMove, min(dy, MaxRelMove))
	c.mu.Lock()
	if buttons&^c.relBtn != 0 {
		defer c.wake()
	}
	defer c.mu.Unlock()
	c.relBtn = buttons
	for first := true; first || dx != 0 || dy != 0; first = false {
		sx, sy := int(clampI8(dx)), int(clampI8(dy))
		r := RelReport(buttons, sx, sy, 0, 0)
		if err := c.relW.WriteReport(r[:]); err != nil {
			return err
		}
		dx -= sx
		dy -= sy
	}
	return nil
}

// ReleaseAll releases every key and button.
func (c *Controller) ReleaseAll() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var errs []error
	if c.kbd.Reset() {
		errs = append(errs, c.sendKbd())
	}
	if c.absBtn != 0 {
		c.absBtn = 0
		r := AbsReport(0, c.absX, c.absY, 0, 0)
		errs = append(errs, c.absW.WriteReport(r[:]))
	}
	if c.relW != nil && c.relBtn != 0 {
		c.relBtn = 0
		r := RelReport(0, 0, 0, 0, 0)
		errs = append(errs, c.relW.WriteReport(r[:]))
	}
	return errors.Join(errs...)
}

// Resync sends the current state of the keyboard and the pointers again,
// without wheel motion. Call it when the host resumes the bus, so that a
// report that waited in the controller during sleep is followed by the
// current state.
func (c *Controller) Resync() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	errs := []error{c.sendKbd()}
	if c.absSeen || c.absBtn != 0 {
		r := AbsReport(c.absBtn, c.absX, c.absY, 0, 0)
		errs = append(errs, c.absW.WriteReport(r[:]))
	}
	if c.relW != nil {
		r := RelReport(c.relBtn, 0, 0, 0, 0)
		errs = append(errs, c.relW.WriteReport(r[:]))
	}
	return errors.Join(errs...)
}

// MaxPaste is the largest text Paste accepts, in bytes.
const MaxPaste = 64 << 10

// Paste types text as keystrokes for the target layout l. Characters
// that l cannot type are skipped; callers check them first with
// l.Unsupported. It returns the number of skipped characters.
func (c *Controller) Paste(ctx context.Context, text string, l *Layout) (int, error) {
	if len(text) > MaxPaste {
		return 0, errors.New("text too long")
	}
	c.mu.Lock()
	if c.pasting {
		c.mu.Unlock()
		return 0, ErrPasteBusy
	}
	c.pasting = true
	c.mu.Unlock()
	c.wake()
	defer func() {
		c.mu.Lock()
		c.pasting = false
		c.mu.Unlock()
	}()
	if err := c.ReleaseAll(); err != nil {
		return 0, err
	}
	drops := c.kbdDrops()
	skipped := 0
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	for _, r := range text {
		ss, ok := l.Strokes(r)
		if !ok {
			skipped++
			continue
		}
		for _, s := range ss {
			if err := c.stroke(ctx, s); err != nil {
				_ = c.ReleaseAll()
				return skipped, err
			}
		}
	}
	if err := c.ReleaseAll(); err != nil {
		return skipped, err
	}
	if c.kbdDrops() != drops {
		return skipped, ErrPasteLost
	}
	return skipped, nil
}

// stroke presses and releases one key. Modifiers go down in a report of
// their own before the key, so that the host has applied them (AltGr in
// particular) when the key arrives.
func (c *Controller) stroke(ctx context.Context, s Stroke) error {
	c.mu.Lock()
	c.kbd.Reset()
	if s.Shift {
		c.kbd.Press(0xe1)
	}
	if s.AltGr {
		c.kbd.Press(0xe6)
	}
	var err error
	if s.Shift || s.AltGr {
		err = c.sendKbd()
	}
	c.mu.Unlock()
	if err != nil {
		return err
	}
	if s.Shift || s.AltGr {
		if err := sleep(ctx, c.pasteDelay); err != nil {
			return err
		}
	}
	c.mu.Lock()
	c.kbd.Press(s.Usage)
	err = c.sendKbd()
	c.mu.Unlock()
	if err != nil {
		return err
	}
	if err := sleep(ctx, c.pasteDelay); err != nil {
		return err
	}
	c.mu.Lock()
	c.kbd.Reset()
	err = c.sendKbd()
	c.mu.Unlock()
	if err != nil {
		return err
	}
	return sleep(ctx, c.pasteDelay)
}

// MaxType is the longest text Type accepts, in characters.
const MaxType = 64

// Type types text for the target layout l, as a phone keyboard inserts
// it. Unlike Paste it keeps the keys that are held, so that a held Ctrl
// turns "c" into Ctrl+C, and it returns when the text is typed.
// Characters that l cannot type are skipped.
func (c *Controller) Type(ctx context.Context, text string, l *Layout) error {
	if utf8.RuneCountInString(text) > MaxType {
		return errors.New("text too long")
	}
	c.mu.Lock()
	if c.pasting {
		c.mu.Unlock()
		return ErrPasteBusy
	}
	c.pasting = true
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.pasting = false
		c.mu.Unlock()
	}()
	c.wake()
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	for _, r := range text {
		ss, _ := l.Strokes(r)
		for _, s := range ss {
			if err := c.typeStroke(ctx, s); err != nil {
				return err
			}
		}
	}
	return nil
}

// typeStroke presses and releases one key on top of the held keys. The
// Shift or AltGr that the stroke needs goes down first, in a report of its
// own, as in stroke.
func (c *Controller) typeStroke(ctx context.Context, s Stroke) error {
	c.mu.Lock()
	shift := s.Shift && c.kbd.Press(0xe1)
	altGr := s.AltGr && c.kbd.Press(0xe6)
	var err error
	if shift || altGr {
		err = c.sendKbd()
	}
	c.mu.Unlock()
	if err != nil {
		return err
	}
	if shift || altGr {
		if err := sleep(ctx, c.pasteDelay); err != nil {
			return err
		}
	}
	c.mu.Lock()
	key := c.kbd.Press(s.Usage)
	if key {
		err = c.sendKbd()
	}
	c.mu.Unlock()
	if err != nil {
		return err
	}
	if err := sleep(ctx, c.pasteDelay); err != nil {
		return err
	}
	c.mu.Lock()
	changed := key && c.kbd.Release(s.Usage)
	if shift {
		changed = c.kbd.Release(0xe1) || changed
	}
	if altGr {
		changed = c.kbd.Release(0xe6) || changed
	}
	if changed {
		err = c.sendKbd()
	}
	c.mu.Unlock()
	if err != nil {
		return err
	}
	return sleep(ctx, c.pasteDelay)
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// SetLEDs records the host LED state and notifies subscribers.
func (c *Controller) SetLEDs(l LEDs) {
	c.ledMu.Lock()
	defer c.ledMu.Unlock()
	if l == c.leds {
		return
	}
	c.leds = l
	for ch := range c.ledSubs {
		select {
		case <-ch:
		default:
		}
		ch <- l
	}
}

// LEDs returns the current LED state.
func (c *Controller) LEDs() LEDs {
	c.ledMu.Lock()
	defer c.ledMu.Unlock()
	return c.leds
}

// SubscribeLEDs returns a channel that receives LED changes and a cancel func.
func (c *Controller) SubscribeLEDs() (<-chan LEDs, func()) {
	ch := make(chan LEDs, 1)
	c.ledMu.Lock()
	c.ledSubs[ch] = struct{}{}
	c.ledMu.Unlock()
	return ch, func() {
		c.ledMu.Lock()
		delete(c.ledSubs, ch)
		c.ledMu.Unlock()
	}
}
