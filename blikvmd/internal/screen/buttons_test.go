package screen

import (
	"reflect"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) at(d time.Duration) time.Time { c.t = c.t.Add(d); return c.t }

func newButtons() (*Buttons, *clock) {
	return &Buttons{T: DefaultTiming()}, &clock{t: time.Unix(1000, 0)}
}

func acts(a ...Action) []Action { return a }

func TestShortPressShowsInfo(t *testing.T) {
	b, c := newButtons()
	b.Event(KeyInfo, true, c.at(0))
	if got := b.Tick(c.at(300 * time.Millisecond)); got != nil {
		t.Fatalf("tick %v", got)
	}
	if got := b.Event(KeyInfo, false, c.at(100*time.Millisecond)); !reflect.DeepEqual(got, acts(ActInfo)) {
		t.Fatalf("release %v", got)
	}
	if !b.InfoActive(c.at(9 * time.Second)) {
		t.Fatal("info gone early")
	}
	if b.InfoActive(c.at(time.Second)) {
		t.Fatal("info still shown after 10 s")
	}
}

func TestLongPressReboots(t *testing.T) {
	b, c := newButtons()
	b.Event(KeyInfo, true, c.at(0))
	if got := b.Tick(c.at(500 * time.Millisecond)); !reflect.DeepEqual(got, acts(ActHoldStart)) {
		t.Fatalf("threshold %v", got)
	}
	if p := b.HoldProgress(c.at(2 * time.Second)); p < 0.39 || p > 0.41 {
		t.Fatalf("progress %v at 2 s", p)
	}
	if got := b.Tick(c.at(3 * time.Second)); !reflect.DeepEqual(got, acts(ActCountdown)) {
		t.Fatalf("hold end %v", got)
	}
	if got := b.Event(KeyInfo, false, c.at(100*time.Millisecond)); got != nil {
		t.Fatalf("release after the bar filled %v", got)
	}
	if n := b.CountdownLeft(c.at(1900 * time.Millisecond)); n != 3 {
		t.Fatalf("countdown left %d", n)
	}
	if got := b.Tick(c.at(2 * time.Second)); got != nil {
		t.Fatalf("early reboot %v", got)
	}
	if got := b.Tick(c.at(time.Second)); !reflect.DeepEqual(got, acts(ActReboot)) {
		t.Fatalf("countdown end %v", got)
	}
	if b.Phase() != Rebooting {
		t.Fatal(b.Phase())
	}
	if got := b.Event(KeyDisplayToggle, true, c.at(0)); got != nil {
		t.Fatalf("button after reboot started %v", got)
	}
}

func TestEarlyReleaseCancels(t *testing.T) {
	b, c := newButtons()
	b.Event(KeyInfo, true, c.at(0))
	b.Tick(c.at(time.Second))
	if b.Phase() != Holding {
		t.Fatal(b.Phase())
	}
	if got := b.Event(KeyInfo, false, c.at(3*time.Second)); !reflect.DeepEqual(got, acts(ActCancel)) {
		t.Fatalf("release %v", got)
	}
	if b.Phase() != Idle || b.InfoActive(c.t) {
		t.Fatal("not idle, or info shown after a cancelled hold")
	}
	if got := b.Tick(c.at(10 * time.Second)); got != nil {
		t.Fatalf("tick after cancel %v", got)
	}
}

func TestReleaseAfterThresholdWithoutTick(t *testing.T) {
	b, c := newButtons()
	b.Event(KeyInfo, true, c.at(0))
	if got := b.Event(KeyInfo, false, c.at(800*time.Millisecond)); !reflect.DeepEqual(got, acts(ActCancel)) {
		t.Fatalf("%v", got)
	}
}

func TestCancelDuringCountdown(t *testing.T) {
	for _, key := range []int{KeyInfo, KeyDisplayToggle} {
		b, c := newButtons()
		b.Event(KeyInfo, true, c.at(0))
		got := b.Tick(c.at(6 * time.Second))
		if !reflect.DeepEqual(got, acts(ActHoldStart, ActCountdown)) {
			t.Fatalf("tick %v", got)
		}
		b.Event(KeyInfo, false, c.at(0))
		if got := b.Event(key, true, c.at(2*time.Second)); !reflect.DeepEqual(got, acts(ActCancel)) {
			t.Fatalf("key %d during countdown: %v", key, got)
		}
		b.Event(key, false, c.at(0))
		if got := b.Tick(c.at(10 * time.Second)); got != nil || b.Phase() != Idle {
			t.Fatalf("key %d: reboot after cancel %v", key, got)
		}
	}
}

func TestToggleKey(t *testing.T) {
	b, c := newButtons()
	if got := b.Event(KeyDisplayToggle, true, c.at(0)); !reflect.DeepEqual(got, acts(ActToggle)) {
		t.Fatal(got)
	}
	if got := b.Event(KeyDisplayToggle, false, c.at(0)); got != nil {
		t.Fatal(got)
	}
	b.Event(KeyInfo, true, c.at(0))
	b.Tick(c.at(time.Second))
	if got := b.Event(KeyDisplayToggle, true, c.at(0)); got != nil {
		t.Fatalf("toggle during hold %v", got)
	}
}
