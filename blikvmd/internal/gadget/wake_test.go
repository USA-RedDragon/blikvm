//go:build linux

package gadget

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/hid"
)

func testBus(t *testing.T, wakeup bool) (*Bus, *atomic.Int32) {
	t.Helper()
	b := newBus("test", wakeup, slog.New(slog.NewTextHandler(io.Discard, nil)))
	var n atomic.Int32
	b.trigger = func() error { n.Add(1); return nil }
	b.timeout = 500 * time.Millisecond
	return b, &n
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestBusWakeOnResume(t *testing.T) {
	b, n := testBus(t, true)
	var resumed atomic.Int32
	b.OnResume(func() { resumed.Add(1) })
	b.setState("configured")
	b.Wake()
	if n.Load() != 0 || b.Hold() {
		t.Fatal("woke an awake host")
	}
	b.setState("suspended")
	if !b.Hold() || !b.Status().HostAsleep {
		t.Fatalf("not asleep: %+v", b.Status())
	}
	b.Wake()
	b.Wake()
	if n.Load() != 1 || b.Hold() || b.Status().Wake != hid.WakeActive {
		t.Fatalf("wake: %d triggers, %+v", n.Load(), b.Status())
	}
	b.setState("configured")
	if !b.Hold() || resumed.Load() != 0 {
		t.Fatal("resume counted before the bus settled")
	}
	waitFor(t, "resume", func() bool { return resumed.Load() == 1 })
	if st := b.Status(); st.Wake != hid.WakeDone || st.HostAsleep || b.Hold() {
		t.Fatalf("after resume: %+v", st)
	}
	time.Sleep(600 * time.Millisecond)
	if b.Status().Wake != hid.WakeDone {
		t.Fatal("timeout overwrote a successful wakeup")
	}
}

func TestBusWakeTimeout(t *testing.T) {
	b, n := testBus(t, true)
	var failed atomic.Int32
	b.OnWakeFailed(func() { failed.Add(1) })
	b.setState("configured")
	b.setState("suspended")
	b.Wake()
	waitFor(t, "failure", func() bool { return failed.Load() == 1 })
	st := b.Status()
	if st.Wake != hid.WakeFailed || st.WakeError == "" || !b.Hold() {
		t.Fatalf("after timeout: %+v", st)
	}
	b.Wake()
	if n.Load() != 1 {
		t.Fatal("retried at once")
	}
	b.now = func() time.Time { return time.Now().Add(wakeRetry) }
	b.Wake()
	if n.Load() != 2 {
		t.Fatal("no retry after the retry interval")
	}
}

func TestBusDeliveryProvesWake(t *testing.T) {
	b, _ := testBus(t, true)
	var resumed atomic.Int32
	b.OnResume(func() { resumed.Add(1) })
	b.setState("configured")
	b.setState("suspended")
	b.Wake()
	b.deliveredReport()
	waitFor(t, "resume", func() bool { return resumed.Load() == 1 })
	if st := b.Status(); st.HostAsleep || st.Wake != hid.WakeDone {
		t.Fatalf("after delivery: %+v", st)
	}
}

func TestBusStallStartsWake(t *testing.T) {
	b, n := testBus(t, true)
	b.setState("configured")
	b.stalledReport()
	if n.Load() != 0 || !b.Status().Stalled {
		t.Fatalf("stall without input: %d triggers, %+v", n.Load(), b.Status())
	}
	b.deliveredReport()
	b.Wake()
	b.stalledReport()
	if n.Load() != 1 {
		t.Fatalf("stall after input: %d triggers", n.Load())
	}
	if b.Hold() {
		t.Fatal("a stall must not hold reports")
	}
}

func TestBusWakeupOff(t *testing.T) {
	b, n := testBus(t, false)
	b.setState("configured")
	b.setState("suspended")
	b.Wake()
	if st := b.Status(); n.Load() != 0 || st.Wake != hid.WakeFailed || st.WakeError == "" {
		t.Fatalf("%d triggers, %+v", n.Load(), st)
	}
}

func TestBusTriggerError(t *testing.T) {
	b, _ := testBus(t, true)
	b.trigger = func() error { return errors.New("permission denied") }
	b.setState("configured")
	b.setState("suspended")
	b.Wake()
	if st := b.Status(); st.Wake != hid.WakeFailed {
		t.Fatalf("%+v", st)
	}
}

func TestEndpointHoldsReportsWhileAsleep(t *testing.T) {
	b, _ := testBus(t, true)
	b.timeout = time.Minute
	b.setState("configured")
	b.setState("suspended")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	e := &Endpoint{f: w, ch: make(chan []byte, 16), done: make(chan struct{}), bus: b,
		log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	e.wg.Add(1)
	go e.writer()
	defer e.Close()
	_ = e.WriteReport([]byte{1})
	_ = e.WriteReport([]byte{2})
	got := make(chan []byte, 4)
	go func() {
		buf := make([]byte, 16)
		for {
			n, err := r.Read(buf)
			if err != nil {
				return
			}
			got <- append([]byte(nil), buf[:n]...)
		}
	}()
	select {
	case p := <-got:
		t.Fatalf("report %x written while asleep", p)
	case <-time.After(50 * time.Millisecond):
	}
	b.Wake()
	select {
	case p := <-got:
		if len(p) != 1 || p[0] != 2 {
			t.Fatalf("got %x, want the newest report 02", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("report not written after wake")
	}
	if e.Drops() != 1 {
		t.Fatalf("drops %d, want 1", e.Drops())
	}
}

func TestBusBlinkDoesNotRelease(t *testing.T) {
	b, _ := testBus(t, true)
	var resumed atomic.Int32
	b.OnResume(func() { resumed.Add(1) })
	b.setState("configured")
	b.setState("suspended")
	b.Wake()
	b.setState("configured")
	b.setState("suspended")
	time.Sleep(3 * resumeSettle)
	if resumed.Load() != 0 || b.Status().Wake != hid.WakeActive {
		t.Fatalf("a short resume counted: %d, %+v", resumed.Load(), b.Status())
	}
	if b.Hold() {
		t.Fatal("reports held during the wakeup")
	}
}

func TestFailedWakeCallbackMayLock(t *testing.T) {
	b, _ := testBus(t, true)
	b.trigger = func() error { return errors.New("permission denied") }
	done := make(chan struct{})
	b.OnWakeFailed(func() { b.Status(); close(done) })
	b.setState("configured")
	b.setState("suspended")
	b.Wake()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("failure callback did not run")
	}
}
