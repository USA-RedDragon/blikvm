package atx

import (
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"
)

type fakeOut struct {
	mu     sync.Mutex
	v      bool
	events []bool
	closed bool
	fail   bool
}

func (f *fakeOut) Set(p bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail && p {
		return errors.New("boom")
	}
	f.v = p
	f.events = append(f.events, p)
	return nil
}
func (f *fakeOut) Close() error { f.mu.Lock(); f.closed = true; f.mu.Unlock(); return nil }
func (f *fakeOut) get() (bool, []bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.v, append([]bool(nil), f.events...)
}

type fakeIn struct{ v bool }

func (f *fakeIn) Get() (bool, error) { return f.v, nil }
func (f *fakeIn) Close() error       { return nil }

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

func setup() (*ATX, *fakeOut, *fakeOut) {
	p, r := &fakeOut{}, &fakeOut{}
	a := New(Lines{Power: p, Reset: r, PowerLED: &fakeIn{v: true}, HDDLED: &fakeIn{}},
		Timings{PowerShort: 30 * time.Millisecond, PowerLong: 120 * time.Millisecond, Reset: 30 * time.Millisecond}, "enabled", quiet())
	return a, p, r
}

func waitIdle(t *testing.T, a *ATX) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for a.State().Busy {
		if time.Now().After(deadline) {
			t.Fatal("press did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestOutputsIdleLow(t *testing.T) {
	_, p, r := setup()
	for _, o := range []*fakeOut{p, r} {
		v, ev := o.get()
		if v || len(ev) != 1 || ev[0] {
			t.Fatalf("output not driven low at start: %v %v", v, ev)
		}
	}
}

func TestPressAndRelease(t *testing.T) {
	a, p, r := setup()
	start := time.Now()
	if err := a.Press(PowerShort); err != nil {
		t.Fatal(err)
	}
	if v, _ := p.get(); !v {
		t.Fatal("power not pressed")
	}
	if err := a.Press(Reset); !errors.Is(err, ErrBusy) {
		t.Fatalf("second press: %v, want ErrBusy", err)
	}
	waitIdle(t, a)
	if el := time.Since(start); el < 30*time.Millisecond {
		t.Fatalf("released after %v", el)
	}
	v, ev := p.get()
	if v || len(ev) != 3 || ev[1] != true || ev[2] != false {
		t.Fatalf("power events %v", ev)
	}
	if v, _ := r.get(); v {
		t.Fatal("reset touched")
	}
	if err := a.Press(Reset); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, a)
	if _, ev := r.get(); len(ev) != 3 {
		t.Fatalf("reset events %v", ev)
	}
}

func TestLongPressDuration(t *testing.T) {
	a, p, _ := setup()
	start := time.Now()
	if err := a.Press(PowerLong); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, a)
	if el := time.Since(start); el < 120*time.Millisecond {
		t.Fatalf("long press lasted %v", el)
	}
	if v, _ := p.get(); v {
		t.Fatal("still pressed")
	}
}

func TestCloseReleases(t *testing.T) {
	a, p, _ := setup()
	if err := a.Press(PowerLong); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	v, _ := p.get()
	if v || !p.closed {
		t.Fatal("close did not release and close the line")
	}
	if err := a.Press(PowerShort); err == nil {
		t.Fatal("press after close succeeded")
	}
}

func TestFailedPressReleases(t *testing.T) {
	a, p, _ := setup()
	p.fail = true
	if err := a.Press(PowerShort); err == nil {
		t.Fatal("want error")
	}
	if a.State().Busy {
		t.Fatal("busy after failure")
	}
	if v, _ := p.get(); v {
		t.Fatal("pressed after failure")
	}
}

func TestUnknownAndMissing(t *testing.T) {
	a := New(Lines{}, Timings{}, "disabled", quiet())
	if err := a.Press("smash"); !errors.Is(err, ErrUnknownAction) {
		t.Fatal(err)
	}
	if err := a.Press(Reset); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	if s := a.State(); s.Enabled {
		t.Fatal("enabled without lines")
	}
}

func TestLEDState(t *testing.T) {
	a, _, _ := setup()
	s := a.State()
	if !s.PowerLED || s.HDDLED || !s.Enabled {
		t.Fatalf("state %+v", s)
	}
}

func TestDryRun(t *testing.T) {
	d := &DryRunOutput{Name: "x", Log: quiet()}
	a := New(Lines{Power: d}, Timings{PowerShort: time.Millisecond}, "dry-run", quiet())
	if err := a.Press(PowerShort); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, a)
}
